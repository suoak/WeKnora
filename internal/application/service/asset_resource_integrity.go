package service

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

const resourceOwnerKnowledgeAsset = "knowledge_asset"

var (
	errLegacyHashInitNonWeb = fmt.Errorf(
		"non-web principal cannot initialize legacy resource hash: %w", access.ErrForbidden,
	)
	errLegacyHashInitProtected = fmt.Errorf(
		"protected knowledge resource cannot be mutated by legacy hash init: %w", access.ErrForbidden,
	)
)

// legacyHashInitAuthority records the live message or temporary_document owner
// binding and byte operation that authorized lazy hash initialization.
type legacyHashInitAuthority struct {
	OwnerType string
	OwnerID   string
	Operation types.ResourceOperation
}

type legacyContentHashInitAuthorizer interface {
	AuthorizeLegacyContentHashInit(
		ctx context.Context,
		resource *types.StoredResource,
	) (legacyHashInitAuthority, error)
}

// AuthorizeLegacyContentHashInit verifies that the current caller is an active
// Web human user with live workspace membership, live Personal Key policy (if
// keyed), active issuer/owner workspaces, and live ownership of an active
// non-knowledge message or unexpired temporary_document resource whose
// content_hash is still empty.
//
// All authorization facts are re-read from live stores on a stripped context so
// incoming cached role, key, tenant, or portal snapshots cannot authorize reads.
func (l *AssetResourceAccessLoader) AuthorizeLegacyContentHashInit(
	ctx context.Context,
	resource *types.StoredResource,
) (legacyHashInitAuthority, error) {
	var empty legacyHashInitAuthority
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if l == nil || l.db == nil || !eligibleLegacyHashResource(resource) {
		return empty, access.ErrForbidden
	}

	principal, ok := types.PrincipalFromContext(ctx)
	if !ok || !principal.Valid() {
		return empty, access.ErrUnauthorized
	}
	if principal.Type != types.PrincipalWebUser {
		return empty, errLegacyHashInitNonWeb
	}
	caller := types.CallerFromContext(ctx)
	if caller.TenantID == 0 || principal.ID != caller.UserID || types.IsSyntheticUserID(principal.ID) {
		return empty, access.ErrUnauthorized
	}

	scope, keyed := types.TenantAPIKeyScopeFromContext(ctx)
	// Discard every request-carried value (cached roles, tenant info, portal
	// caches, legacy read scopes) while preserving cancellation and deadline.
	fresh := freshGrantPolicyContext(ctx)
	db := l.db.WithContext(fresh)

	if err := requireActiveGrantTenants(db, caller.TenantID, resource.TenantID); err != nil {
		return empty, err
	}

	// Never touch resources carrying any knowledge or knowledge_asset binding,
	// matching the database retention trigger boundary.
	var protectedCount int64
	if err := db.Table("resource_bindings").
		Where("resource_id = ? AND owner_type IN ?", resource.ID,
			[]string{types.ResourceOwnerKnowledge, resourceOwnerKnowledgeAsset}).
		Count(&protectedCount).Error; err != nil {
		return empty, err
	}
	if protectedCount > 0 {
		return empty, errLegacyHashInitProtected
	}

	if caller.TenantID != resource.TenantID {
		return empty, access.ErrForbidden
	}

	var identity assetAccessIdentity
	if err := db.Table("users").Select("id,is_active,is_system_admin,updated_at").
		Where("id=? AND deleted_at IS NULL", principal.ID).Take(&identity).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return empty, access.ErrForbidden
		}
		return empty, err
	}
	if !identity.IsActive {
		return empty, access.ErrUnauthorized
	}

	var member types.TenantMember
	err := db.Table("tenant_members").Where("user_id=? AND tenant_id=? AND deleted_at IS NULL",
		principal.ID, caller.TenantID).Take(&member).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return empty, access.ErrForbidden
		}
		return empty, err
	}
	memberActive := member.Status == types.TenantMemberStatusActive && member.Role.IsValid()
	if !memberActive {
		return empty, access.ErrForbidden
	}

	fresh = withWebGrantIdentity(fresh, principal.ID, caller.TenantID, member.Role)
	if keyed {
		fresh = types.WithTenantAPIKeyScope(fresh, scope)
	}
	db = l.db.WithContext(fresh)

	bindings, err := loadResourceOwnerBindings(db, resource)
	if err != nil {
		return empty, err
	}
	sorted := append([]resourceOwnerBinding(nil), bindings...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].OwnerType != sorted[j].OwnerType {
			return sorted[i].OwnerType < sorted[j].OwnerType
		}
		return sorted[i].OwnerID < sorted[j].OwnerID
	})

	for _, binding := range sorted {
		if binding.OwnerType != types.ResourceOwnerMessage &&
			binding.OwnerType != types.ResourceOwnerTemporaryDocument {
			continue
		}
		op := grantBindingOperation(bindings, binding)
		_, keyCtx, credErr := l.liveAssetCredential(fresh, op)
		if credErr != nil {
			continue
		}
		if err := keyCtx.Err(); err != nil {
			return empty, err
		}
		keyDB := l.db.WithContext(keyCtx)
		grant := &types.ResourceAccessGrant{
			IssuerPrincipalType: principal.Type,
			IssuerPrincipalID:   principal.ID,
			IssuerUserID:        caller.UserID,
			IssuerTenantID:      caller.TenantID,
			OwnerType:           binding.OwnerType,
			OwnerID:             binding.OwnerID,
		}
		if !webGrantOwnerAllowed(keyCtx, keyDB, resource, grant, memberActive) ||
			denyIfReferenceDetached(keyDB, resource, grant) != nil {
			continue
		}
		if err := keyCtx.Err(); err != nil {
			return empty, err
		}
		return legacyHashInitAuthority{
			OwnerType: binding.OwnerType,
			OwnerID:   binding.OwnerID,
			Operation: op,
		}, nil
	}
	return empty, access.ErrForbidden
}

func eligibleLegacyHashResource(resource *types.StoredResource) bool {
	if resource == nil || resource.ID == "" || resource.TenantID == 0 || resource.Handle == "" {
		return false
	}
	if resource.State != types.ResourceStateActive || resource.DeletedAt.Valid {
		return false
	}
	if resource.ExpiresAt != nil && !resource.ExpiresAt.After(nowUTC()) {
		return false
	}
	if resource.ContentHash != "" || resource.Size < 0 {
		return false
	}
	provider := strings.ToLower(strings.TrimSpace(resource.Provider))
	if provider == "" || provider == "dummy" || strings.TrimSpace(resource.PhysicalPath) == "" {
		return false
	}
	pathBackendID, innerPath, scoped := types.ParseStorageBackendPath(resource.PhysicalPath)
	if scoped {
		if pathBackendID != resource.StorageBackendID {
			return false
		}
	} else {
		innerPath = resource.PhysicalPath
	}
	return types.ParseProviderScheme(innerPath) == provider
}

var _ legacyContentHashInitAuthorizer = (*AssetResourceAccessLoader)(nil)
