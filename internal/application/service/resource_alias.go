package service

import (
	"context"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// ResolveRegisteredResourceAlias canonicalizes only registered physical aliases.
// It never registers a locator, chooses a tenant from request metadata, or treats
// an authorization failure as an unregistered path.
func (s *resourceCatalog) ResolveRegisteredResourceAlias(ctx context.Context, value string) (*types.StoredResource, error) {
	if _, ref := types.ParseResourcePath(value); ref {
		return nil, nil
	}
	lookup, ok := s.repo.(interfaces.RegisteredResourceAliasRepository)
	if !ok {
		return nil, nil
	}
	rows, err := lookup.FindRegisteredResourceAliases(ctx, value)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	backend, inner, scoped := types.ParseStorageBackendPath(value)
	if !scoped {
		inner = value
	}
	var matches []*types.StoredResource
	for i := range rows {
		r := &rows[i]
		storedBackend, storedInner, storedScoped := types.ParseStorageBackendPath(r.PhysicalPath)
		if !storedScoped {
			storedInner = r.PhysicalPath
		}
		if storedInner != inner || (scoped && r.StorageBackendID != backend) {
			continue
		}
		if r.ID == "" || r.TenantID == 0 || r.Handle == "" ||
			(storedScoped && storedBackend != r.StorageBackendID) ||
			types.ParseProviderScheme(storedInner) != r.Provider {
			return nil, access.ErrForbidden
		}
		if _, valid := types.ParseResourcePath(types.BuildResourcePath(r.Handle)); !valid {
			return nil, access.ErrForbidden
		}
		matches = append(matches, r)
	}
	if len(matches) != 1 {
		return nil, access.ErrForbidden
	}
	r := matches[0]
	if r.State != types.ResourceStateActive || r.DeletedAt.Valid ||
		(r.ExpiresAt != nil && !r.ExpiresAt.After(time.Now().UTC())) {
		return nil, access.ErrForbidden
	}
	if err := s.checkAssetResourceRead(ctx, types.BuildResourcePath(r.Handle)); err != nil {
		return nil, err
	}
	if s.authority == nil {
		return nil, access.ErrForbidden
	}
	if reader, ok := s.authority.(interface {
		CheckRegisteredResourceRead(context.Context, *types.StoredResource) error
	}); ok {
		err = reader.CheckRegisteredResourceRead(ctx, r)
	} else {
		_, err = s.authority.IssueGrantAuthority(ctx, r)
	}
	if err != nil {
		return nil, err
	}
	return r, nil
}

// CheckRegisteredResourceRead keeps admitted source parsing separate from URL
// issuance. Workers cannot mint grants for persistent assets, but may read a
// live source binding under their existing exact KB task and source policy.
func (l *AssetResourceAccessLoader) CheckRegisteredResourceRead(ctx context.Context, r *types.StoredResource) error {
	p, _ := types.PrincipalFromContext(ctx)
	if p.Type != types.PrincipalSystemTask || (r != nil && r.Lifecycle == types.ResourceLifecycleTemporary) {
		_, err := l.IssueGrantAuthority(ctx, r)
		return err
	}
	kb, tenant, admitted := access.TaskKBGrant(ctx)
	if l == nil || l.db == nil || r == nil || !admitted || tenant != r.TenantID ||
		p.ID != tenantIDString(tenant)+":"+kb {
		return access.ErrForbidden
	}
	db := l.db.WithContext(ctx)
	if err := requireActiveGrantTenants(db, tenant, r.TenantID); err != nil {
		return err
	}
	live, err := knowledgeBaseLive(db, kb, tenant)
	if err != nil {
		return err
	}
	if !live {
		return access.ErrForbidden
	}
	bindings, err := loadResourceOwnerBindings(db, r)
	if err != nil {
		return err
	}
	for _, b := range bindings {
		if b.OwnerType != types.ResourceOwnerKnowledge {
			continue
		}
		ownerKB, live := knowledgeBaseOf(db, r.TenantID, b.OwnerID)
		if !live || ownerKB != kb {
			continue
		}
		if err := types.CheckLegacySourceRead(db, b.OwnerID, kb); err != nil {
			return err
		}
		return nil
	}
	return access.ErrForbidden
}
