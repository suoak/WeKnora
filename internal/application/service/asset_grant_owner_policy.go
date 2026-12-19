package service

import (
	"context"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// temporaryDocumentLiveSQL keeps expiry comparison timezone-correct on SQLite.
// Timestamps stored there are text with their original offsets; lexical
// comparison of e.g. +08:00 against a UTC bind can accept an expired row.
// julianday parses the offset, and invalid values yield NULL (fail closed).
func temporaryDocumentLiveSQL(db *gorm.DB) string {
	if db != nil && db.Name() == "sqlite" {
		return "julianday(expires_at)>julianday(?)"
	}
	return "expires_at>?"
}

// Both the issuer workspace and the resource workspace must still be active.
// Membership alone cannot keep an anonymous capability alive after suspension.
func requireActiveGrantTenants(db *gorm.DB, issuer, owner uint64) error {
	if db == nil || issuer == 0 || owner == 0 {
		return access.ErrForbidden
	}
	wanted := int64(2)
	if issuer == owner {
		wanted = 1
	}
	var live int64
	if err := db.Table("tenants").Where("id IN ? AND status='active' AND deleted_at IS NULL",
		[]uint64{issuer, owner}).Count(&live).Error; err != nil {
		return err
	}
	if live != wanted {
		return access.ErrForbidden
	}
	return nil
}

// RevalidateIssuedGrantContext carries the verified server identity through the
// storage boundary. An anonymous transport context must not replace the issuer
// after the authority check and break private-document reads.
func (l *AssetResourceAccessLoader) RevalidateIssuedGrantContext(ctx context.Context,
	grant *types.ResourceAccessGrant,
) (context.Context, error) {
	if err := l.RevalidateIssuedGrant(ctx, grant); err != nil {
		return nil, err
	}
	fresh := freshGrantPolicyContext(ctx)
	if externalMachineGrant(grant) {
		resource, err := loadGrantResource(l.db.WithContext(fresh), grant.ResourceID)
		if err != nil {
			return nil, err
		}
		return l.machineGrantPolicy(fresh, grant, resource)
	}
	if tenantAPIGrant(grant) {
		return l.liveTenantAPIGrantContext(fresh, grant)
	}
	if grant.IssuerPrincipalType == types.PrincipalWebUser {
		var member types.TenantMember
		err := l.db.WithContext(fresh).Where("user_id=? AND tenant_id=? AND deleted_at IS NULL",
			grant.IssuerUserID, grant.IssuerTenantID).Take(&member).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
		role := types.TenantRoleViewer
		if err == nil && member.Status == types.TenantMemberStatusActive && member.Role.IsValid() {
			role = member.Role
		}
		fresh = withWebGrantIdentity(fresh, grant.IssuerUserID, grant.IssuerTenantID, role)
		_, keyed, err := l.liveIssuedCredential(fresh, types.ResourceOperation(grant.Operation), grant)
		return keyed, err
	}
	fresh = types.WithCaller(fresh, types.Caller{
		TenantID: grant.IssuerTenantID,
		UserID:   grant.IssuerUserID, Role: types.TenantRoleViewer,
	})
	fresh = types.WithPrincipal(fresh, types.Principal{Type: grant.IssuerPrincipalType, ID: grant.IssuerPrincipalID})
	return types.WithExecutionTenant(fresh, grant.IssuerTenantID), nil
}

// strippedRequestContext keeps the incoming request's cancellation and
// deadline while discarding every request-carried value. Redemption is
// unauthenticated transport: the persisted grant row and live stores are the
// only authority, so requester-supplied identity, credential scope, legacy
// read markers or portal cache entries must neither help nor block a decision.
type strippedRequestContext struct {
	parent context.Context
}

func (s strippedRequestContext) Deadline() (time.Time, bool) { return s.parent.Deadline() }
func (s strippedRequestContext) Done() <-chan struct{}       { return s.parent.Done() }
func (s strippedRequestContext) Err() error                  { return s.parent.Err() }
func (s strippedRequestContext) Value(any) any               { return nil }

func withoutRequestValues(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return strippedRequestContext{parent: ctx}
}

// freshGrantPolicyContext starts a policy phase with no inherited request
// values, no cached portal snapshot and no legacy read scope.
func freshGrantPolicyContext(ctx context.Context) context.Context {
	fresh := types.WithPrivateKBOwnerReadFactLoader(types.WithLegacyReadScope(withoutRequestValues(ctx)), nil)
	return access.WithoutPortalReadFactReuse(access.WithoutPortalSnapshotReads(fresh))
}

// withWebGrantIdentity installs a complete server-side web identity built from
// persisted evidence: caller, explicit principal, legacy user id, tenant role
// and execution tenant all agree, so PrivateKBReadUser and DocumentReader see
// the same subject.
func withWebGrantIdentity(ctx context.Context, userID string, tenantID uint64, role types.TenantRole) context.Context {
	caller := types.Caller{TenantID: tenantID, UserID: userID, Role: role}.Normalize()
	ctx = types.WithCaller(ctx, caller)
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: userID})
	ctx = context.WithValue(ctx, types.UserIDContextKey, userID)
	ctx = context.WithValue(ctx, types.TenantRoleContextKey, caller.Role)
	return types.WithExecutionTenant(ctx, tenantID)
}

// Web-owned chat resources use the same current session policy as chat reads.
// A live resource handle or governance role alone is never session authority.
func webGrantOwnerAllowed(ctx context.Context, db *gorm.DB, resource *types.StoredResource,
	grant *types.ResourceAccessGrant, memberActive bool,
) bool {
	if !memberActive || grant.IssuerTenantID != resource.TenantID || grant.IssuerUserID == "" {
		return false
	}
	var owner struct {
		SessionID, ResourceRef string
		ImageRefs              types.JSON
	}
	switch grant.OwnerType {
	case types.ResourceOwnerMessage:
		if db.Table("messages").Select("session_id").Where("id=? AND deleted_at IS NULL", grant.OwnerID).
			Take(&owner).Error != nil {
			return false
		}
	case types.ResourceOwnerTemporaryDocument:
		if db.Table("temporary_documents").Select("session_id,resource_ref,image_refs").
			Where("id=? AND tenant_id=? AND deleted_at IS NULL AND status IN ? AND "+temporaryDocumentLiveSQL(db),
				grant.OwnerID, resource.TenantID,
				[]string{
					types.TemporaryDocumentStatusUploaded, types.TemporaryDocumentStatusProcessing,
					types.TemporaryDocumentStatusReady,
				}, time.Now().UTC()).Take(&owner).Error != nil {
			return false
		}
		reference := types.BuildResourcePath(resource.Handle)
		referenced := owner.ResourceRef == reference
		for _, image := range temporaryDocumentImageRefs(owner.ImageRefs) {
			referenced = referenced || image.URL == reference || image.OriginalRef == reference
		}
		if !referenced {
			return false
		}
	default:
		return false
	}
	if owner.SessionID == "" {
		return false
	}
	_, err := loadSessionForRead(ctx, repository.NewSessionRepository(db), resource.TenantID,
		types.SessionOwnerIDFromContext(ctx), owner.SessionID)
	return err == nil
}
