package service

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/journal"
	"github.com/Tencent/WeKnora/internal/types"
)

// ErrPersonalDeleteUnavailable means no trusted asset lifecycle service is wired.
var ErrPersonalDeleteUnavailable = errors.New("personal delete lifecycle unavailable")

// ErrPersonalDeleteConflict reports a reused operation_id with different key,
// target, reason or payload. It never returns the previous result to another key.
var ErrPersonalDeleteConflict = errors.New("delete operation_id conflicts with a previous request")

// PersonalDeleteRequest carries identifiers and retry identity, never authority.
type PersonalDeleteRequest struct {
	KnowledgeID string `json:"knowledge_id"`
	OperationID string `json:"operation_id"`
	Reason      string `json:"reason"`
}

// PersonalDeleteResult is the safe recycle acknowledgement. It never contains
// document titles, bodies, storage paths, tokens or key material.
type PersonalDeleteResult struct {
	KnowledgeID string `json:"knowledge_id"`
	RecordID    string `json:"record_id"`
	State       string `json:"state"`
	Version     int64  `json:"version"`
}

func (s *PersonalContent) deleteCredential(ctx context.Context) (*types.TenantAPIKey, error) {
	scope, ok := types.TenantAPIKeyScopeFromContext(ctx)
	caller := types.CallerFromContext(ctx)
	p, human := ctx.Value(types.PrincipalContextKey).(types.Principal)
	if s == nil || s.DB == nil || s.Keys == nil || s.Members == nil || s.Employees == nil || !ok ||
		scope.ScopeType != types.APIKeyScopeUserMCP ||
		scope.FullAccess ||
		!human ||
		p.Type != types.PrincipalWebUser ||
		p.ID == "" ||
		caller.UserID != p.ID ||
		!scope.HasCapability(types.APIKeyCapabilityDeleteContent) {
		return nil, access.ErrForbidden
	}
	key, err := s.Keys.GetUserMCPAPIKey(ctx, p.ID, scope.KeyID)
	if err != nil {
		return nil, err
	}
	if key == nil || !key.IsUserMCP() || key.FullAccess || key.OwnerUserID == nil || *key.OwnerUserID != p.ID ||
		key.RevokedAt != nil ||
		key.ExpiresAt != nil && !key.ExpiresAt.After(time.Now()) ||
		!(types.TenantAPIKeyScope{Capabilities: key.Capabilities}).HasCapability(types.APIKeyCapabilityDeleteContent) {
		return nil, access.ErrForbidden
	}
	eligible, err := s.Employees.IsEnterpriseEmployee(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	if !eligible {
		return nil, access.ErrForbidden
	}
	return key, nil
}

// authorizeDelete rechecks the persisted document target, live Key scope,
// current membership, private owner, shares and KB write policy. No tenant,
// KB or role supplied by the client is trusted.
func (s *PersonalContent) authorizeDelete(ctx context.Context, knowledgeID string,
) (context.Context, *types.KnowledgeBase, error) {
	key, err := s.deleteCredential(ctx)
	if err != nil {
		return ctx, nil, err
	}
	owner := *key.OwnerUserID
	var row struct {
		ID              string
		TenantID        uint64
		KnowledgeBaseID string
		DeletedAt       *time.Time
		Metadata        types.JSON
	}
	// Read the persisted identity without a soft-delete or asset-visibility
	// filter so an idempotent retry can re-authorize a document already in the
	// recycle bin and receive its previous result. A new deletion on a trashed
	// row still fails inside the Trash transaction.
	if err := s.DB.WithContext(ctx).Raw(
		`SELECT id, tenant_id, knowledge_base_id, deleted_at, metadata FROM knowledges WHERE id=?`,
		knowledgeID).Scan(&row).Error; err != nil || row.ID != knowledgeID {
		return ctx, nil, access.ErrForbidden
	}
	if err := access.RejectMovingKnowledge(&types.Knowledge{Metadata: types.JSON(row.Metadata)}); err != nil {
		return ctx, nil, err
	}
	kb, err := s.KBs.GetKnowledgeBaseByID(ctx, row.KnowledgeBaseID)
	if err != nil || kb == nil {
		return ctx, nil, access.ErrForbidden
	}
	if kb.ID != row.KnowledgeBaseID || kb.TenantID != row.TenantID || kb.DeletedAt.Valid || kb.IsTemporary {
		return ctx, nil, access.ErrForbidden
	}
	tenant, err := s.Tenants.GetTenantByID(ctx, kb.TenantID)
	if err != nil || tenant == nil || tenant.Status != "active" {
		return ctx, nil, access.ErrForbidden
	}
	members, err := s.Members.ListByUser(ctx, owner)
	if err != nil {
		return ctx, nil, err
	}
	base := &access.LiveDocumentBaseVerifier{Members: s.Members, Keys: s.Keys}
	for _, member := range members {
		// A personal key acts only inside its owner's own active workspace.
		// Membership in another workspace, a cross-workspace share or another
		// tenant never grants deletion authority over this document.
		if member == nil || member.UserID != owner || member.TenantID != kb.TenantID ||
			member.Status != types.TenantMemberStatusActive || member.DeletedAt.Valid ||
			!member.Role.IsValid() || !member.Role.HasPermission(types.TenantRoleContributor) {
			continue
		}
		fresh, e := base.PrivateWorkspaceContext(ctx, member.TenantID)
		if e != nil {
			continue
		}
		scope, _ := types.TenantAPIKeyScopeFromContext(fresh)
		scope.Capabilities = types.NormalizeAPIKeyCapabilities(key.Capabilities)
		scope.FullAccess = false
		fresh = types.WithTenantAPIKeyScope(fresh, scope)
		if !scope.AllowsKnowledgeBase(kb.ID) {
			continue
		}
		// Same-workspace current Editor grant plus the explicit delete grant.
		// Cross-workspace organization/agent shares never authorize deletion.
		if kb.TenantID != member.TenantID || access.CheckKBContentCreate(fresh, kb, s.Shares) != nil {
			continue
		}
		grant, e := access.ResolveKB(
			fresh,
			access.KBRequest{Caller: types.CallerFromContext(fresh)},
			kb,
			types.OrgRoleEditor,
			s.Shares,
			nil,
		)
		if e != nil {
			continue
		}
		fresh = context.WithValue(grant.Context(fresh), types.TenantInfoContextKey, tenant)
		if access.RequireKBDeleteContentWrite(fresh, kb) != nil {
			continue
		}
		return fresh, kb, nil
	}
	return ctx, nil, access.ErrForbidden
}

// Delete moves one document into the existing recoverable Trash lifecycle
// through the same trusted authorizer and transaction used by web deletion.
func (s *PersonalContent) Delete(ctx context.Context, req PersonalDeleteRequest) (*PersonalDeleteResult, error) {
	if s == nil || s.Assets == nil || s.DB == nil || s.Keys == nil || s.Members == nil || s.KBs == nil ||
		s.Tenants == nil || s.Employees == nil {
		return nil, ErrPersonalDeleteUnavailable
	}
	knowledgeID := strings.TrimSpace(req.KnowledgeID)
	operationID := strings.TrimSpace(req.OperationID)
	if knowledgeID == "" || operationID == "" || len(operationID) > 64 ||
		strings.ContainsAny(operationID, "\r\n\x00") || len(req.Reason) > 2048 {
		return nil, ErrPersonalContentArguments
	}
	scoped, _, err := s.authorizeDelete(ctx, knowledgeID)
	if err != nil {
		return nil, err
	}
	results, err := s.Assets.Trash(scoped, AssetTrashRequest{
		IDs: []string{knowledgeID}, Reason: req.Reason, OperationID: operationID,
	})
	if err != nil {
		if errors.Is(err, journal.ErrReplayMismatch) {
			return nil, ErrPersonalDeleteConflict
		}
		return nil, err
	}
	if len(results) != 1 {
		return nil, access.ErrForbidden
	}
	return &PersonalDeleteResult{
		KnowledgeID: results[0].KnowledgeID,
		RecordID:    results[0].RecordID,
		State:       string(results[0].State),
		Version:     results[0].Version,
	}, nil
}
