package service

import (
	"context"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

var _ interfaces.RegisteredResourceAliasCatalog = (*resourceCatalog)(nil)

// ResolveRegisteredResourceAlias canonicalizes only registered physical aliases.
// It never registers a locator, chooses a tenant from request metadata, or treats
// an authorization failure as an unregistered path.
// Differently wrapped raw aliases remain unsupported by KB/message-scoped
// binding lookups; callers there must use the canonical resource reference.
// Originals and attachments require the existing download-grade authority.
func (s *resourceCatalog) ResolveRegisteredResourceAlias(
	ctx context.Context, value string,
) (*types.StoredResource, error) {
	if _, ref := types.ParseResourcePath(value); ref {
		return nil, nil
	}
	lookup, ok := s.repo.(interfaces.RegisteredResourceAliasRepository)
	if !ok {
		return nil, access.ErrForbidden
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
	_, err = s.authority.IssueGrantAuthority(ctx, r)
	if err != nil {
		return nil, err
	}
	return r, nil
}
