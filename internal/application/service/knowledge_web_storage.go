package service

import (
	"context"
	"os"
	"strings"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// strictWebSourceStorage never converts an owner backend resolution failure
// into a read from the process-wide default backend. Legacy fallback remains
// available only outside the admitted Web scope.
func (s *knowledgeService) strictWebSourceStorage(ctx context.Context, kb *types.KnowledgeBase,
	path string,
) (interfaces.FileService, error) {
	owner, _ := ctx.Value(types.TenantInfoContextKey).(*types.Tenant)
	if kb == nil || owner == nil || owner.ID != kb.TenantID || s.storageResolver == nil {
		return nil, access.ErrForbidden
	}
	backend, provider := "", kb.GetStorageProvider()
	if kb.StorageBackendID != nil {
		backend = strings.TrimSpace(*kb.StorageBackendID)
	}
	if _, resourceReference := types.ParseResourcePath(path); resourceReference {
		if s.resourceCatalog == nil {
			return nil, access.ErrForbidden
		}
		_, resource, err := s.resourceCatalog.ResolvePath(ctx, path)
		if err != nil || resource == nil || resource.TenantID != owner.ID {
			return nil, access.ErrForbidden
		}
		backend, provider = resource.StorageBackendID, resource.Provider
	} else if id, inner, wrapped := types.ParseStorageBackendPath(path); wrapped {
		backend, provider = id, types.ParseProviderScheme(inner)
	} else if inferred := types.ParseProviderScheme(path); inferred != "" {
		provider = inferred
	}
	files, resolvedProvider, err := s.storageResolver.ResolveFileService(ctx, owner, backend, provider,
		strings.TrimSpace(os.Getenv("LOCAL_STORAGE_BASE_DIR")))
	if err != nil || files == nil || (provider != "" && resolvedProvider != provider) {
		return nil, access.ErrForbidden
	}
	return files, nil
}
