package storageurl

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	filesvc "github.com/Tencent/WeKnora/internal/application/service/file"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type resolverCatalogStub struct {
	resources  map[string]*types.StoredResource
	resolveErr error
	token      string
}

func (c *resolverCatalogStub) Register(
	context.Context, uint64, string, interfaces.ResourceRegistration,
) (string, error) {
	return "", nil
}

func (c *resolverCatalogStub) Resolve(_ context.Context, ref string) (*types.StoredResource, error) {
	if c.resolveErr != nil {
		return nil, c.resolveErr
	}
	res, ok := c.resources[ref]
	if !ok {
		return nil, errors.New("resource not found")
	}
	copyRes := *res
	return &copyRes, nil
}

func (c *resolverCatalogStub) ResolvePath(ctx context.Context, value string) (string, *types.StoredResource, error) {
	if _, ok := types.ParseResourcePath(value); !ok {
		return value, nil, nil
	}
	res, err := c.Resolve(ctx, value)
	if err != nil {
		return "", nil, err
	}
	return res.PhysicalPath, res, nil
}

func (c *resolverCatalogStub) Bind(context.Context, string, string, string, string) error { return nil }
func (c *resolverCatalogStub) Release(context.Context, string, string, string) (int64, error) {
	return 0, nil
}
func (c *resolverCatalogStub) MarkDeleted(context.Context, string) error { return nil }
func (c *resolverCatalogStub) CreateAccessGrant(context.Context, string, time.Duration) (string, error) {
	if c.token != "" {
		return c.token, nil
	}
	return "GrantTokenResolver1234", nil
}

func (c *resolverCatalogStub) ResolveAccessGrant(context.Context, string) (*types.StoredResource, error) {
	return nil, nil
}

func (c *resolverCatalogStub) CreateAccessGrantWithLegacyHashInit(
	ctx context.Context,
	reference string,
	ttl time.Duration,
	hashFn interfaces.ResourceContentHasher,
) (string, error) {
	res, ok := c.resources[reference]
	if !ok {
		return "", errors.New("resource not found")
	}
	if res.ContentHash == "" && hashFn != nil {
		copyRes := *res
		h, sz, err := hashFn(ctx, &copyRes)
		if err != nil {
			return "", err
		}
		res.ContentHash = h
		res.Size = sz
	}
	return c.CreateAccessGrant(ctx, reference, ttl)
}

type fakeStorageBackendResolver struct {
	backends          map[string]*types.StorageBackend
	legacyAliases     map[string]*types.StorageBackend
	defaultBackend    *types.StorageBackend
	services          map[string]interfaces.FileService
	resolveBackendErr error
	resolveFileErr    error
	backendCalls      int
	fileCalls         int
}

func (r *fakeStorageBackendResolver) ResolveBackend(
	_ context.Context,
	tenant *types.Tenant,
	backendID, provider string,
) (*types.StorageBackend, error) {
	r.backendCalls++
	if r.resolveBackendErr != nil {
		return nil, r.resolveBackendErr
	}
	if backendID != "" {
		b := r.backends[backendID]
		if b == nil {
			return nil, errors.New("storage backend not found")
		}
		return b, nil
	}
	if provider != "" && r.legacyAliases != nil {
		if b := r.legacyAliases[provider]; b != nil {
			return b, nil
		}
	}
	return r.defaultBackend, nil
}

func (r *fakeStorageBackendResolver) ResolveFileService(
	_ context.Context,
	tenant *types.Tenant,
	backendID, provider, _ string,
) (interfaces.FileService, string, error) {
	r.fileCalls++
	if r.resolveFileErr != nil {
		return nil, "", r.resolveFileErr
	}
	if svc, ok := r.services[backendID]; ok {
		if b := r.backends[backendID]; b != nil {
			return svc, b.Provider, nil
		}
		return svc, provider, nil
	}
	return nil, "", errors.New("storage backend not found")
}

type trackingPhysicalFileService struct {
	stubFileService
	data  string
	reads int
}

func (s *trackingPhysicalFileService) GetFile(context.Context, string) (io.ReadCloser, error) {
	s.reads++
	return io.NopCloser(strings.NewReader(s.data)), nil
}

func TestFileServiceResolverResourceLookupErrorFailsClosed(t *testing.T) {
	const ref = "resource://AbCdEfGhIjKlMnOpQrStUv"
	catalog := &resolverCatalogStub{resolveErr: errors.New("db unavailable")}
	defaultSvc := filesvc.NewResourceCatalogFileService(&trackingPhysicalFileService{data: "default"}, catalog)
	resolver := NewFileServiceResolver(&types.Tenant{ID: 7}, defaultSvc)

	require.Nil(t, resolver.ResolveFileService(ref), "lookup errors must fail closed instead of falling back")
}

func TestFileServiceResolverPreservesAlreadyHashedAndCrossTenantGrants(t *testing.T) {
	const ref = "resource://AbCdEfGhIjKlMnOpQrStUv"
	catalog := &resolverCatalogStub{
		resources: map[string]*types.StoredResource{
			ref: {
				ID:               "res-hashed",
				Handle:           "AbCdEfGhIjKlMnOpQrStUv",
				TenantID:         99, // different owner tenant (shared KB)
				StorageBackendID: "owner-backend",
				Provider:         "local",
				PhysicalPath:     "storage://owner-backend/local://99/doc.png",
				ContentHash:      strings.Repeat("a", 64),
				State:            types.ResourceStateActive,
			},
		},
	}
	defaultPhysical := &trackingPhysicalFileService{data: "unused"}
	defaultSvc := filesvc.NewResourceCatalogFileService(defaultPhysical, catalog)
	storage := &fakeStorageBackendResolver{}
	resolver := NewFileServiceResolver(&types.Tenant{ID: 7}, defaultSvc, storage)

	resolved := resolver.ResolveFileService(ref)
	require.Equal(t, defaultSvc, resolved)
	require.Zero(t, storage.backendCalls, "already-hashed resources must preserve direct defaultSvc path")
	require.Zero(t, defaultPhysical.reads)
}

func TestFileServiceResolverRoutesEmptyHashToExactNonDefaultBackend(t *testing.T) {
	t.Setenv("APP_EXTERNAL_URL", "https://weknora.example.com")
	const handle = "AbCdEfGhIjKlMnOpQrStU1"
	ref := types.BuildResourcePath(handle)
	archiveBody := "bytes-on-archive-backend"

	catalog := &resolverCatalogStub{
		resources: map[string]*types.StoredResource{
			ref: {
				ID:               "res-archive",
				Handle:           handle,
				TenantID:         7,
				StorageBackendID: "backend-archive",
				Provider:         "local",
				PhysicalPath:     types.BuildStorageBackendPath("backend-archive", "local://7/exports/old.png"),
				State:            types.ResourceStateActive,
			},
		},
	}
	processDefaultPhysical := &trackingPhysicalFileService{data: "wrong-process-default"}
	tenantDefaultPhysical := &trackingPhysicalFileService{data: "wrong-tenant-default"}
	archivePhysical := &trackingPhysicalFileService{data: archiveBody}

	defaultSvc := filesvc.NewResourceCatalogFileService(processDefaultPhysical, catalog)
	storage := &fakeStorageBackendResolver{
		defaultBackend: &types.StorageBackend{
			ID: "backend-default", TenantID: 7, Provider: "local", Status: types.StorageBackendStatusActive,
		},
		backends: map[string]*types.StorageBackend{
			"backend-default": {
				ID: "backend-default", TenantID: 7, Provider: "local", Status: types.StorageBackendStatusActive,
			},
			"backend-archive": {
				ID: "backend-archive", TenantID: 7, Provider: "local", Status: types.StorageBackendStatusActive,
			},
		},
		services: map[string]interfaces.FileService{
			"backend-default": filesvc.NewResourceCatalogFileService(
				filesvc.NewBackendScopedFileService("backend-default", tenantDefaultPhysical), catalog,
			),
			"backend-archive": filesvc.NewResourceCatalogFileService(
				filesvc.NewBackendScopedFileService("backend-archive", archivePhysical), catalog,
			),
		},
	}

	resolver := NewFileServiceResolver(&types.Tenant{ID: 7}, defaultSvc, storage)
	out := NewRewriter(resolver, "TEST").Ref(context.Background(), ref)
	require.Equal(t, "https://weknora.example.com/r/GrantTokenResolver1234", out)
	require.Equal(t, 1, archivePhysical.reads)
	require.Zero(t, processDefaultPhysical.reads, "must never read process default")
	require.Zero(t, tenantDefaultPhysical.reads, "must never read changed tenant default")

	sum := sha256.Sum256([]byte(archiveBody))
	require.Equal(t, hex.EncodeToString(sum[:]), catalog.resources[ref].ContentHash)
	require.EqualValues(t, len(archiveBody), catalog.resources[ref].Size)
}

func TestFileServiceResolverRejectsUnresolvedOrMismatchedEmptyHashBackend(t *testing.T) {
	const handle = "AbCdEfGhIjKlMnOpQrStU2"
	ref := types.BuildResourcePath(handle)

	cases := []struct {
		name     string
		resource *types.StoredResource
		storage  *fakeStorageBackendResolver
	}{
		{
			name: "nil_storage_resolver",
			resource: &types.StoredResource{
				ID: "r1", Handle: handle, TenantID: 7, StorageBackendID: "backend-archive",
				Provider: "local", PhysicalPath: "storage://backend-archive/local://7/a.png",
				State: types.ResourceStateActive,
			},
			storage: nil,
		},
		{
			name: "backend_lookup_error",
			resource: &types.StoredResource{
				ID: "r2", Handle: handle, TenantID: 7, StorageBackendID: "backend-archive",
				Provider: "local", PhysicalPath: "storage://backend-archive/local://7/a.png",
				State: types.ResourceStateActive,
			},
			storage: &fakeStorageBackendResolver{resolveBackendErr: errors.New("backend db error")},
		},
		{
			name: "backend_disabled",
			resource: &types.StoredResource{
				ID: "r3", Handle: handle, TenantID: 7, StorageBackendID: "backend-archive",
				Provider: "local", PhysicalPath: "storage://backend-archive/local://7/a.png",
				State: types.ResourceStateActive,
			},
			storage: &fakeStorageBackendResolver{
				backends: map[string]*types.StorageBackend{
					"backend-archive": {
						ID: "backend-archive", TenantID: 7, Provider: "local",
						Status: types.StorageBackendStatusDisabled,
					},
				},
			},
		},
		{
			name: "backend_wrong_tenant",
			resource: &types.StoredResource{
				ID: "r4", Handle: handle, TenantID: 7, StorageBackendID: "backend-archive",
				Provider: "local", PhysicalPath: "storage://backend-archive/local://7/a.png",
				State: types.ResourceStateActive,
			},
			storage: &fakeStorageBackendResolver{
				backends: map[string]*types.StorageBackend{
					"backend-archive": {
						ID: "backend-archive", TenantID: 8, Provider: "local",
						Status: types.StorageBackendStatusActive,
					},
				},
			},
		},
		{
			name: "backend_wrong_provider",
			resource: &types.StoredResource{
				ID: "r5", Handle: handle, TenantID: 7, StorageBackendID: "backend-archive",
				Provider: "local", PhysicalPath: "storage://backend-archive/local://7/a.png",
				State: types.ResourceStateActive,
			},
			storage: &fakeStorageBackendResolver{
				backends: map[string]*types.StorageBackend{
					"backend-archive": {
						ID: "backend-archive", TenantID: 7, Provider: "s3",
						Status: types.StorageBackendStatusActive,
					},
				},
			},
		},
		{
			name: "dummy_provider",
			resource: &types.StoredResource{
				ID: "r6", Handle: handle, TenantID: 7, StorageBackendID: "",
				Provider: "dummy", PhysicalPath: "dummy://7/a.png",
				State: types.ResourceStateActive,
			},
			storage: &fakeStorageBackendResolver{},
		},
		{
			name: "scoped_path_backend_mismatch",
			resource: &types.StoredResource{
				ID: "r7", Handle: handle, TenantID: 7, StorageBackendID: "backend-a",
				Provider: "local", PhysicalPath: "storage://backend-b/local://7/a.png",
				State: types.ResourceStateActive,
			},
			storage: &fakeStorageBackendResolver{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			catalog := &resolverCatalogStub{resources: map[string]*types.StoredResource{ref: tc.resource}}
			defaultSvc := filesvc.NewResourceCatalogFileService(&trackingPhysicalFileService{data: "default"}, catalog)
			var resolvers []interfaces.StorageBackendResolver
			if tc.storage != nil {
				resolvers = append(resolvers, tc.storage)
			}
			resolver := NewFileServiceResolver(&types.Tenant{ID: 7}, defaultSvc, resolvers...)
			require.Nil(t, resolver.ResolveFileService(ref), "must fail closed without falling back to defaultSvc")
		})
	}
}

func TestFileServiceResolverEmptyBackendIDUsesVerifiedLegacyAliasOrExplicitConfigOnly(t *testing.T) {
	t.Setenv("APP_EXTERNAL_URL", "https://weknora.example.com")
	const handle = "AbCdEfGhIjKlMnOpQrStU3"
	ref := types.BuildResourcePath(handle)

	t.Run("rejects_changed_non_alias_tenant_default_backend", func(t *testing.T) {
		catalog := &resolverCatalogStub{
			resources: map[string]*types.StoredResource{
				ref: {
					ID: "r-legacy", Handle: handle, TenantID: 7, StorageBackendID: "",
					Provider: "local", PhysicalPath: "local://7/exports/a.png",
					State: types.ResourceStateActive,
				},
			},
		}
		defaultSvc := filesvc.NewResourceCatalogFileService(&trackingPhysicalFileService{data: "default"}, catalog)
		storage := &fakeStorageBackendResolver{
			defaultBackend: &types.StorageBackend{
				ID: "backend-new-default", TenantID: 7, Provider: "local",
				Status: types.StorageBackendStatusActive, LegacyAlias: false,
			},
		}
		resolver := NewFileServiceResolver(&types.Tenant{ID: 7}, defaultSvc, storage)
		require.Nil(t, resolver.ResolveFileService(ref),
			"non-alias tenant default backend must not be used for empty-backend legacy resource")
	})

	t.Run("accepts_verified_legacy_alias_backend", func(t *testing.T) {
		aliasBody := "verified-legacy-alias-bytes"
		catalog := &resolverCatalogStub{
			resources: map[string]*types.StoredResource{
				ref: {
					ID: "r-alias", Handle: handle, TenantID: 7, StorageBackendID: "",
					Provider: "local", PhysicalPath: "local://7/exports/a.png",
					State: types.ResourceStateActive,
				},
			},
		}
		aliasPhysical := &trackingPhysicalFileService{data: aliasBody}
		defaultSvc := filesvc.NewResourceCatalogFileService(&trackingPhysicalFileService{data: "default"}, catalog)
		aliasBackend := &types.StorageBackend{
			ID: "backend-legacy-local", TenantID: 7, Provider: "local",
			Status: types.StorageBackendStatusActive, LegacyAlias: true,
		}
		storage := &fakeStorageBackendResolver{
			backends:      map[string]*types.StorageBackend{"backend-legacy-local": aliasBackend},
			legacyAliases: map[string]*types.StorageBackend{"local": aliasBackend},
			services: map[string]interfaces.FileService{
				"backend-legacy-local": filesvc.NewResourceCatalogFileService(
					filesvc.NewBackendScopedFileService("backend-legacy-local", aliasPhysical), catalog,
				),
			},
		}
		resolver := NewFileServiceResolver(&types.Tenant{ID: 7}, defaultSvc, storage)
		out := NewRewriter(resolver, "TEST").Ref(context.Background(), ref)
		require.Equal(t, "https://weknora.example.com/r/GrantTokenResolver1234", out)
		require.Equal(t, 1, aliasPhysical.reads)
		sum := sha256.Sum256([]byte(aliasBody))
		require.Equal(t, hex.EncodeToString(sum[:]), catalog.resources[ref].ContentHash)
	})

	t.Run("rejects_changed_owner_storage_engine_config_same_size_different_bytes", func(t *testing.T) {
		baseDir := t.TempDir()
		t.Setenv("LOCAL_STORAGE_BASE_DIR", baseDir)
		changedFile := filepath.Join(baseDir, "changed-prefix", "7", "exports", "a.txt")
		require.NoError(t, os.MkdirAll(filepath.Dir(changedFile), 0o755))
		require.NoError(t, os.WriteFile(changedFile, []byte("DIFFERENT!"), 0o644))

		catalog := &resolverCatalogStub{
			resources: map[string]*types.StoredResource{
				ref: {
					ID: "r-mutable-cfg", Handle: handle, TenantID: 7, StorageBackendID: "",
					Provider: "local", PhysicalPath: "local://7/exports/a.txt",
					Size: 10, State: types.ResourceStateActive,
				},
			},
		}
		defaultPhysical := &trackingPhysicalFileService{data: "ORIGINAL!!"}
		defaultSvc := filesvc.NewResourceCatalogFileService(defaultPhysical, catalog)
		ownerTenant := &types.Tenant{
			ID: 7,
			StorageEngineConfig: &types.StorageEngineConfig{
				DefaultProvider: "local",
				Local:           &types.LocalEngineConfig{PathPrefix: "changed-prefix"},
			},
		}

		// Neither nil storageResolver nor a resolver with no verified LegacyAlias
		// may fall back to mutable ownerTenant.StorageEngineConfig.
		for _, resolvers := range [][]interfaces.StorageBackendResolver{
			nil,
			{&fakeStorageBackendResolver{}},
		} {
			resolver := NewFileServiceResolver(ownerTenant, defaultSvc, resolvers...)
			require.Nil(t, resolver.ResolveFileService(ref),
				"mutable owner StorageEngineConfig without verified LegacyAlias must fail closed")
			out := NewRewriter(resolver, "TEST").Ref(context.Background(), ref)
			require.Equal(t, ref, out)
			require.Empty(t, catalog.resources[ref].ContentHash)
			require.Zero(t, defaultPhysical.reads)
		}
	})

	t.Run("explicit_scoped_non_resource_lookup_error_fails_closed", func(t *testing.T) {
		storage := &fakeStorageBackendResolver{resolveFileErr: errors.New("backend missing")}
		defaultSvc := &trackingPhysicalFileService{data: "default"}
		resolver := NewFileServiceResolver(&types.Tenant{ID: 7}, defaultSvc, storage)
		require.Nil(t, resolver.ResolveFileService("storage://backend-missing/local://7/a.png"),
			"explicit backend lookup error must not fall back to defaultSvc")
	})
}
