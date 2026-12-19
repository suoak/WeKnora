package service

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
)

func tenantAPIGrant(grant *types.ResourceAccessGrant) bool {
	return grant != nil && (grant.IssuerPrincipalType == types.PrincipalAPITenant ||
		grant.IssuerPrincipalType == types.PrincipalAPIExternalUser)
}

// Reconstruct the API identity from the persisted issuer and current credential,
// never from the anonymous transport's scope or its original request snapshot.
func (l *AssetResourceAccessLoader) liveTenantAPIGrantContext(
	ctx context.Context, grant *types.ResourceAccessGrant,
) (context.Context, error) {
	if !tenantAPIGrant(grant) || grant.CredentialKeyID == 0 || grant.IssuerTenantID == 0 || grant.IssuerUserID != "" {
		return nil, access.ErrForbidden
	}
	fresh := freshGrantPolicyContext(ctx)
	db := l.db.WithContext(fresh)
	var key types.TenantAPIKey
	if err := db.Select("id,tenant_id,owner_user_id,scope_type,full_access,knowledge_base_ids,"+
		"capabilities,revoked_at,expires_at").Where("id=?", grant.CredentialKeyID).Take(&key).Error; err != nil {
		return nil, access.ErrForbidden
	}
	if key.ScopeType != types.APIKeyScopeTenant || key.TenantID == nil || *key.TenantID != grant.IssuerTenantID ||
		key.OwnerUserID != nil || key.RevokedAt != nil ||
		key.ExpiresAt != nil && !key.ExpiresAt.After(time.Now().UTC()) {
		return nil, access.ErrForbidden
	}
	if err := requireActiveGrantTenants(db, grant.IssuerTenantID, grant.IssuerTenantID); err != nil {
		return nil, err
	}
	var tenant struct {
		APIPrincipalConfig *string
	}
	if err := db.Table("tenants").Select("api_principal_config").Where("id=?", grant.IssuerTenantID).
		Take(&tenant).Error; err != nil {
		return nil, err
	}
	var policy types.APIPrincipalConfig
	if tenant.APIPrincipalConfig != nil && json.Unmarshal([]byte(*tenant.APIPrincipalConfig), &policy) != nil {
		return nil, access.ErrForbidden
	}
	tenantID := strconv.FormatUint(grant.IssuerTenantID, 10)
	if grant.IssuerPrincipalType == types.PrincipalAPITenant {
		if grant.IssuerPrincipalID != tenantID || policy.Mode == types.APIPrincipalModeSignedToken ||
			(policy.Mode == types.APIPrincipalModeDirect && policy.RequireDirectHeader) {
			return nil, access.ErrForbidden
		}
	} else {
		externalID, ok := strings.CutPrefix(grant.IssuerPrincipalID, tenantID+":")
		if !ok || strings.TrimSpace(externalID) == "" ||
			(policy.Mode != types.APIPrincipalModeDirect && policy.Mode != types.APIPrincipalModeSignedToken) {
			return nil, access.ErrForbidden
		}
		if policy.Mode == types.APIPrincipalModeSignedToken {
			secret, ok := utils.DecryptStoredSecretLenient(policy.HMACSecret)
			if !ok || strings.TrimSpace(secret) == "" {
				return nil, access.ErrForbidden
			}
		}
	}
	scope := types.TenantAPIKeyScope{
		KeyID: key.ID, ScopeType: key.ScopeType, FullAccess: key.FullAccess,
		KnowledgeBaseIDs: key.KnowledgeBaseIDs, Capabilities: key.Capabilities,
	}
	capability := types.APIKeyCapabilityRetrieve
	if grant.OwnerType != types.ResourceOwnerKnowledge {
		capability = types.APIKeyCapabilityChat
		// Public capability URLs cannot bypass a newly restricted KB scope.
		if scope.IsKnowledgeBaseRestricted() {
			return nil, access.ErrForbidden
		}
	}
	if !scope.FullAccess && !scope.HasCapability(capability) {
		return nil, access.ErrForbidden
	}
	role := types.TenantRoleViewer
	if scope.FullAccess {
		role = types.TenantRoleOwner
	}
	fresh = types.WithCaller(fresh, types.Caller{
		TenantID: grant.IssuerTenantID,
		Role:     role,
	})
	fresh = types.WithPrincipal(fresh, types.Principal{Type: grant.IssuerPrincipalType, ID: grant.IssuerPrincipalID})
	fresh = types.WithTenantAPIKeyScope(fresh, scope)
	return types.WithExecutionTenant(fresh, grant.IssuerTenantID), nil
}

func (l *AssetResourceAccessLoader) tenantAPIKnowledgeAllowed(ctx context.Context,
	grant *types.ResourceAccessGrant,
) bool {
	live, err := l.liveTenantAPIGrantContext(ctx, grant)
	if err != nil || grant.KnowledgeID == "" || grant.KnowledgeBaseID == "" {
		return false
	}
	db := l.db.WithContext(live)
	var kb types.KnowledgeBase
	if err := db.Where("id=? AND deleted_at IS NULL", grant.KnowledgeBaseID).Take(&kb).Error; err != nil ||
		kb.IsTemporary || requireActiveGrantTenants(db, grant.IssuerTenantID, kb.TenantID) != nil {
		return false
	}
	// Private access is a Web-user grant. A compatibility identity or an
	// optional read-guard plugin must never turn a tenant key into that user.
	var private int64
	if err := db.Table("feishu_private_kbs").Where("kb_id=?", kb.ID).Count(&private).Error; err != nil || private != 0 {
		return false
	}
	required := types.OrgRoleViewer
	if grant.Operation == string(types.ResourceDownload) {
		required = types.OrgRoleEditor
	}
	if _, err := access.ResolveKB(live, access.KBRequest{Caller: types.CallerFromContext(live)},
		&kb, required, l.shares, l.agents); err != nil {
		return false
	}
	if types.CheckKnowledgeSourceAuthority(db, grant.KnowledgeID, kb.ID) != nil {
		return false
	}
	if l.document != nil && l.document.enabled {
		if l.document.reader == nil {
			return false
		}
		readOp := types.DocumentRead
		if mapped, ok := types.ResourceOperation(grant.Operation).DocumentReadOperation(); ok {
			readOp = mapped
		}
		if _, err := l.document.reader.Authorize(live, kb.ID, grant.KnowledgeID, readOp); err != nil {
			return false
		}
	}
	return true
}

func (l *AssetResourceAccessLoader) tenantAPIOwnerAllowed(ctx context.Context,
	grant *types.ResourceAccessGrant, ownerTenant uint64,
) bool {
	live, err := l.liveTenantAPIGrantContext(ctx, grant)
	if err != nil || ownerTenant != grant.IssuerTenantID {
		return false
	}
	db := l.db.WithContext(live)
	resource, err := loadGrantResource(db, grant.ResourceID)
	if err != nil || resource.TenantID != ownerTenant || resource.ContentHash == "" ||
		resource.ContentHash != grant.ContentHash {
		return false
	}
	var owner struct {
		SessionID, ResourceRef string
		ImageRefs              types.JSON
	}
	switch grant.OwnerType {
	case types.ResourceOwnerMessage:
		if db.Table("messages").Select("session_id").Where("id=? AND deleted_at IS NULL", grant.OwnerID).
			Take(&owner).Error != nil || denyIfReferenceDetached(db, resource, grant) != nil {
			return false
		}
	case types.ResourceOwnerTemporaryDocument:
		if db.Table("temporary_documents").Select("session_id,resource_ref,image_refs").
			Where("id=? AND tenant_id=? AND deleted_at IS NULL AND "+temporaryDocumentLiveSQL(db)+" AND status IN ?",
				grant.OwnerID, ownerTenant, time.Now().UTC(), []string{
					types.TemporaryDocumentStatusUploaded, types.TemporaryDocumentStatusProcessing,
					types.TemporaryDocumentStatusReady,
				}).Take(&owner).Error != nil {
			return false
		}
		reference := types.BuildResourcePath(resource.Handle)
		matched := owner.ResourceRef == reference
		for _, image := range temporaryDocumentImageRefs(owner.ImageRefs) {
			matched = matched || image.URL == reference || image.OriginalRef == reference
		}
		if !matched {
			return false
		}
	default:
		return false
	}
	wanted := types.SessionOwnerIDFromContext(live)
	if owner.SessionID == "" || !types.IsAPISessionOwnerID(wanted) {
		return false
	}
	session, err := loadSessionForRead(live, repository.NewSessionRepository(db),
		ownerTenant, wanted, owner.SessionID)
	return err == nil && session != nil && session.UserID == wanted
}
