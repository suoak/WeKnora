package storageurl

import (
	"context"
	"os"
	"strconv"
	"strings"
	"time"

	filesvc "github.com/Tencent/WeKnora/internal/application/service/file"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// LocalStorageBaseDir is the on-disk root used when a reference resolves to the
// local provider.
func LocalStorageBaseDir() string {
	baseDir := strings.TrimSpace(os.Getenv("LOCAL_STORAGE_BASE_DIR"))
	if baseDir == "" {
		baseDir = "/data/files"
	}
	return baseDir
}

// FileServiceResolver resolves and caches one FileService per storage provider.
// The cache is scoped to a single request or outbound message so a long answer
// with many images does not re-create an SDK client per reference.
//
// Not safe for concurrent use; Rewriter drives it from one goroutine at a time.
type FileServiceResolver struct {
	tenant          *types.Tenant
	defaultSvc      interfaces.FileService
	storageResolver interfaces.StorageBackendResolver
	ctx             context.Context
	cache           map[string]interfaces.FileService
}

// NewFileServiceResolver builds a resolver for tenant. defaultSvc is the
// process-wide FileService used for `resource://` handles and as the fallback
// when tenant storage config is missing.
func NewFileServiceResolver(
	tenant *types.Tenant,
	defaultSvc interfaces.FileService,
	storageResolvers ...interfaces.StorageBackendResolver,
) *FileServiceResolver {
	resolver := &FileServiceResolver{
		tenant:     tenant,
		defaultSvc: defaultSvc,
		ctx:        context.Background(),
		cache:      make(map[string]interfaces.FileService),
	}
	if len(storageResolvers) > 0 {
		resolver.storageResolver = storageResolvers[0]
	}
	return resolver
}

// WithContext sets the context used for backend lookups and their logs.
func (r *FileServiceResolver) WithContext(ctx context.Context) *FileServiceResolver {
	if ctx != nil {
		r.ctx = ctx
	}
	return r
}

type resourceCatalogProvider interface {
	ResourceCatalog() interfaces.ResourceCatalog
}

// ResolveFileService implements Resolver.
func (r *FileServiceResolver) ResolveFileService(filePath string) interfaces.FileService {
	if _, ok := types.ParseResourcePath(filePath); ok {
		return r.resolveResourceFileService(filePath)
	}
	backendID, _, _ := types.ParseStorageBackendPath(filePath)
	provider := types.ParseProviderScheme(filePath)
	if provider == "" {
		if r.tenant != nil && r.tenant.StorageEngineConfig != nil {
			provider = strings.ToLower(strings.TrimSpace(r.tenant.StorageEngineConfig.DefaultProvider))
		}
		if provider == "" {
			return nil
		}
	}
	cacheKey := backendID + ":" + provider
	if svc, ok := r.cache[cacheKey]; ok {
		return svc
	}
	if r.storageResolver != nil && r.tenant != nil {
		svc, _, err := r.storageResolver.ResolveFileService(r.ctx, r.tenant, backendID, provider, LocalStorageBaseDir())
		if err == nil {
			r.cache[cacheKey] = svc
			return svc
		}
		logger.Warnf(r.ctx, "resolve storage backend failed: backend_id=%s provider=%s err=%v",
			backendID, provider, err)
		if backendID != "" {
			return nil
		}
	}
	svc := BuildFileServiceForProvider(r.tenant, provider, r.defaultSvc)
	if svc != nil {
		r.cache[cacheKey] = svc
	}
	return svc
}

func (r *FileServiceResolver) resolveResourceFileService(filePath string) interfaces.FileService {
	if r.defaultSvc == nil {
		return nil
	}
	provider, ok := r.defaultSvc.(resourceCatalogProvider)
	if !ok {
		return r.defaultSvc
	}
	catalog := provider.ResourceCatalog()
	if catalog == nil {
		return r.defaultSvc
	}
	resource, err := catalog.Resolve(r.ctx, filePath)
	if err != nil || resource == nil {
		logger.Warnf(r.ctx, "resolve resource metadata failed: ref=%s err=%v", filePath, err)
		return nil
	}
	// Ordinary already-hashed resources need no physical byte read at grant
	// issuance time; keep using defaultSvc so existing same-tenant and
	// cross-workspace shared/private grants remain unchanged.
	if resource.ContentHash != "" {
		return r.defaultSvc
	}
	return r.resolveExactEmptyHashResourceService(resource, catalog)
}

func (r *FileServiceResolver) resolveExactEmptyHashResourceService(
	resource *types.StoredResource,
	catalog interfaces.ResourceCatalog,
) interfaces.FileService {
	if resource == nil || resource.ID == "" || resource.TenantID == 0 ||
		resource.State != types.ResourceStateActive || resource.DeletedAt.Valid {
		return nil
	}
	if resource.ExpiresAt != nil && !resource.ExpiresAt.After(time.Now().UTC()) {
		return nil
	}
	provider := strings.ToLower(strings.TrimSpace(resource.Provider))
	if provider == "" || provider == "dummy" || strings.TrimSpace(resource.PhysicalPath) == "" {
		return nil
	}
	pathBackendID, innerPath, scoped := types.ParseStorageBackendPath(resource.PhysicalPath)
	if scoped {
		if pathBackendID != resource.StorageBackendID {
			return nil
		}
	} else {
		innerPath = resource.PhysicalPath
	}
	if types.ParseProviderScheme(innerPath) != provider {
		return nil
	}
	ownerTenant := r.tenantForResource(resource)
	if ownerTenant == nil {
		return nil
	}

	if resource.StorageBackendID != "" {
		if r.storageResolver == nil {
			return nil
		}
		cacheKey := "resource-backend:" + strconv.FormatUint(resource.TenantID, 10) + ":" +
			resource.StorageBackendID + ":" + provider
		if svc, ok := r.cache[cacheKey]; ok {
			return svc
		}
		backend, err := r.storageResolver.ResolveBackend(r.ctx, ownerTenant, resource.StorageBackendID, provider)
		if err != nil || backend == nil || backend.ID != resource.StorageBackendID ||
			backend.TenantID != resource.TenantID || backend.Status != types.StorageBackendStatusActive ||
			!strings.EqualFold(backend.Provider, provider) {
			logger.Warnf(r.ctx,
				"resolve exact resource backend failed: resource_id=%s backend_id=%s provider=%s err=%v",
				resource.ID, resource.StorageBackendID, provider, err)
			return nil
		}
		svc, resolvedProvider, err := r.storageResolver.ResolveFileService(
			r.ctx, ownerTenant, resource.StorageBackendID, provider, LocalStorageBaseDir(),
		)
		if err != nil || svc == nil || !strings.EqualFold(resolvedProvider, provider) {
			logger.Warnf(r.ctx,
				"resolve exact resource file service failed: resource_id=%s backend_id=%s provider=%s err=%v",
				resource.ID, resource.StorageBackendID, provider, err)
			return nil
		}
		if _, wrapped := svc.(resourceCatalogProvider); !wrapped {
			svc = filesvc.NewResourceCatalogFileService(svc, catalog)
		}
		r.cache[cacheKey] = svc
		return svc
	}

	// Legacy resource with empty storage_backend_id: accept ONLY an explicitly
	// verified legacy alias backend or explicit provider config on the owner
	// tenant, never the process default or a changed non-alias tenant default.
	if r.storageResolver != nil {
		backend, err := r.storageResolver.ResolveBackend(r.ctx, ownerTenant, "", provider)
		if err != nil {
			logger.Warnf(r.ctx, "resolve legacy resource backend failed: resource_id=%s provider=%s err=%v",
				resource.ID, provider, err)
			return nil
		}
		if backend != nil && backend.LegacyAlias && backend.TenantID == resource.TenantID &&
			backend.Status == types.StorageBackendStatusActive && strings.EqualFold(backend.Provider, provider) {
			cacheKey := "resource-legacy:" + strconv.FormatUint(resource.TenantID, 10) + ":" +
				backend.ID + ":" + provider
			if svc, ok := r.cache[cacheKey]; ok {
				return svc
			}
			svc, resolvedProvider, err := r.storageResolver.ResolveFileService(
				r.ctx, ownerTenant, backend.ID, provider, LocalStorageBaseDir(),
			)
			if err != nil || svc == nil || !strings.EqualFold(resolvedProvider, provider) {
				logger.Warnf(r.ctx,
					"resolve legacy alias file service failed: resource_id=%s backend_id=%s provider=%s err=%v",
					resource.ID, backend.ID, provider, err)
				return nil
			}
			if _, wrapped := svc.(resourceCatalogProvider); !wrapped {
				svc = filesvc.NewResourceCatalogFileService(svc, catalog)
			}
			svc = filesvc.WithVerifiedLegacyAlias(svc, backend.ID, provider)
			r.cache[cacheKey] = svc
			return svc
		}
	}

	if !hasExplicitProviderConfig(ownerTenant.StorageEngineConfig, provider) {
		return nil
	}
	cacheKey := "resource-config:" + strconv.FormatUint(resource.TenantID, 10) + ":" + provider
	if svc, ok := r.cache[cacheKey]; ok {
		return svc
	}
	inner, resolvedProvider, err := filesvc.NewFileServiceFromStorageConfig(
		provider, ownerTenant.StorageEngineConfig, LocalStorageBaseDir(),
	)
	if err != nil || inner == nil || !strings.EqualFold(resolvedProvider, provider) {
		logger.Warnf(r.ctx, "build explicit legacy provider service failed: resource_id=%s provider=%s err=%v",
			resource.ID, provider, err)
		return nil
	}
	svc := filesvc.NewResourceCatalogFileService(inner, catalog)
	r.cache[cacheKey] = svc
	return svc
}

func (r *FileServiceResolver) tenantForResource(resource *types.StoredResource) *types.Tenant {
	if resource == nil || resource.TenantID == 0 {
		return nil
	}
	if r.tenant != nil && r.tenant.ID == resource.TenantID {
		return r.tenant
	}
	return &types.Tenant{ID: resource.TenantID}
}

func hasExplicitProviderConfig(sec *types.StorageEngineConfig, provider string) bool {
	if sec == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "local":
		return sec.Local != nil
	case "minio":
		return sec.MinIO != nil
	case "cos":
		return sec.COS != nil
	case "tos":
		return sec.TOS != nil
	case "s3":
		return sec.S3 != nil
	case "obs":
		return sec.OBS != nil &&
			strings.TrimSpace(sec.OBS.Endpoint) != "" &&
			strings.TrimSpace(sec.OBS.BucketName) != ""
	case "oss":
		return sec.OSS != nil
	case "ks3":
		return sec.KS3 != nil
	default:
		return false
	}
}

// BuildFileServiceForProvider selects the FileService for a storage provider.
// The reference's own scheme wins over the tenant DefaultProvider. It falls back
// to the process-wide default FileService (STORAGE_TYPE / env) when tenant
// config is missing — mirrors ImageMultimodalService.resolveFileServiceForPayload
// (issue #1282).
func BuildFileServiceForProvider(
	tenant *types.Tenant,
	provider string,
	defaultSvc interfaces.FileService,
) interfaces.FileService {
	baseDir := LocalStorageBaseDir()
	var sec *types.StorageEngineConfig
	if tenant != nil {
		sec = tenant.StorageEngineConfig
	}

	svc, _, err := filesvc.NewFileServiceFromStorageConfig(provider, sec, baseDir)
	if err == nil {
		return svc
	}
	if provider == "local" {
		externalURL := strings.TrimSpace(os.Getenv("APP_EXTERNAL_URL"))
		return filesvc.NewLocalFileService(baseDir, externalURL)
	}
	if defaultSvc != nil {
		return defaultSvc
	}
	return nil
}

var _ Resolver = (*FileServiceResolver)(nil)
