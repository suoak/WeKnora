package service

import (
	"context"
	"os"

	filesvc "github.com/Tencent/WeKnora/internal/application/service/file"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// This path deliberately does not call ResolveFileService: that factory may
// initialize remote providers. Use only tenant-scoped registry reads.
func (s *StorageBackendService) checkReparseSourceMetadata(
	ctx context.Context,
	catalog interfaces.ResourceCatalog,
	k *types.Knowledge,
) string {
	backend, path, err := s.resolveReparseSourceBinding(ctx, catalog, k)
	if err != nil {
		return "unknown"
	}
	return filesvc.CheckCurrentLocalBackendMetadata(ctx, backend, path, k.TenantID, k.ID)
}

func (s *StorageBackendService) withReparseSourceFile(
	ctx context.Context,
	catalog interfaces.ResourceCatalog,
	k *types.Knowledge,
	use func(*os.File, os.FileInfo) error,
) error {
	backend, path, err := s.resolveReparseSourceBinding(ctx, catalog, k)
	if err != nil {
		return err
	}
	return filesvc.WithCurrentLocalBackendFile(ctx, backend, path, k.TenantID, k.ID, use)
}

func (s *StorageBackendService) resolveReparseSourceBinding(
	ctx context.Context,
	catalog interfaces.ResourceCatalog,
	k *types.Knowledge,
) (*types.StorageBackend, string, error) {
	if s == nil || s.repo == nil || k == nil || k.TenantID == 0 || ctx.Err() != nil {
		return nil, "", types.ErrReparseCleanupReview
	}
	path := k.FilePath
	resourceBackend := ""
	if handle, ok := types.ParseResourcePath(path); ok {
		// Use only the concrete read-only catalog implementation, not an
		// arbitrary adapter whose Resolve might have different side effects.
		reader, ok := catalog.(*resourceCatalog)
		if !ok || reader == nil || reader.repo == nil {
			return nil, "", types.ErrReparseCleanupReview
		}
		scoped, ok := reader.repo.(interface {
			GetReparseResource(context.Context, uint64, string) (*types.StoredResource, error)
		})
		if !ok {
			return nil, "", types.ErrReparseCleanupReview
		}
		resource, err := scoped.GetReparseResource(ctx, k.TenantID, handle)
		if err != nil || resource == nil || resource.Handle != handle || resource.TenantID != k.TenantID ||
			resource.StorageBackendID == "" || resource.State != types.ResourceStateActive ||
			resource.DeletedAt.Valid || resource.Lifecycle != types.ResourceLifecyclePersistent ||
			resource.ExpiresAt != nil || resource.Provider != "local" {
			return nil, "", types.ErrReparseCleanupReview
		}
		path, resourceBackend = resource.PhysicalPath, resource.StorageBackendID
	}
	backendID, _, ok := types.ParseStorageBackendPath(path)
	if !ok || backendID == "" || (resourceBackend != "" && resourceBackend != backendID) {
		return nil, "", types.ErrReparseCleanupReview
	}
	backends, ok := s.repo.(interface {
		GetReparseBackend(context.Context, uint64, string) (*types.StorageBackend, error)
	})
	if !ok || ctx.Err() != nil {
		return nil, "", types.ErrReparseCleanupReview
	}
	backend, err := backends.GetReparseBackend(ctx, k.TenantID, backendID)
	if err != nil || backend == nil || backend.ID != backendID || backend.TenantID != k.TenantID ||
		backend.Provider != "local" || backend.Status != types.StorageBackendStatusActive || backend.DeletedAt.Valid ||
		ctx.Err() != nil {
		return nil, "", types.ErrReparseCleanupReview
	}
	return backend, path, nil
}
