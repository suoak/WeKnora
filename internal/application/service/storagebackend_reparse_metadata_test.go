package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	filesvc "github.com/Tencent/WeKnora/internal/application/service/file"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type reparseMetadataBackends struct {
	interfaces.StorageBackendRepository
	row *types.StorageBackend
	err error
}

func (r *reparseMetadataBackends) GetByID(_ context.Context, _ uint64, _ string) (*types.StorageBackend, error) {
	if r.err != nil {
		return nil, r.err
	}
	if r.row == nil {
		return nil, nil
	}
	// Return a mismatched row too: the real check must validate its identity.
	return r.row, nil
}

func (r *reparseMetadataBackends) GetReparseBackend(
	ctx context.Context,
	tenant uint64,
	id string,
) (*types.StorageBackend, error) {
	return r.GetByID(ctx, tenant, id)
}

type reparseMetadataResources struct {
	interfaces.ResourceRepository
	row *types.StoredResource
	err error
}

func (r *reparseMetadataResources) GetByHandle(context.Context, string) (*types.StoredResource, error) {
	return r.row, r.err
}

func (r *reparseMetadataResources) GetReparseResource(
	_ context.Context,
	_ uint64,
	_ string,
) (*types.StoredResource, error) {
	return r.row, r.err
}

func TestReparseCurrentBackendMetadataThroughProductionWrappers(t *testing.T) {
	root := t.TempDir()
	t.Setenv("LOCAL_STORAGE_BASE_DIR", root)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "7", "doc"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "7", "doc", "original.bin"), []byte("synthetic"), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(root, "not-global"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "nested", "bound", "7", "doc"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "nested", "bound", "7", "doc", "only.bin"), []byte("bound"),
		0o600))
	_, err := os.Stat(filepath.Join(root, "7", "doc", "only.bin"))
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(filepath.Join(root, "not-global", "7", "doc", "original.bin"))
	require.ErrorIs(t, err, os.ErrNotExist)
	physical := types.BuildStorageBackendPath("bound", "local://7/doc/original.bin")
	resource := types.StoredResource{
		Handle: "abcdefghijklmnopqrstuv", TenantID: 7, StorageBackendID: "bound",
		Provider: "local", PhysicalPath: physical, State: types.ResourceStateActive,
		Lifecycle: types.ResourceLifecyclePersistent,
	}
	for _, test := range []struct {
		name   string
		change func(*types.StorageBackend, *types.Knowledge, *types.StoredResource)
		want   string
	}{
		{"catalog_raw_local", nil, "present"},
		{"missing", func(_ *types.StorageBackend, k *types.Knowledge, _ *types.StoredResource) {
			k.FilePath = types.BuildStorageBackendPath("bound", "local://7/doc/missing.bin")
		}, "missing"},
		{"backend_tenant_mismatch", func(b *types.StorageBackend, _ *types.Knowledge,
			_ *types.StoredResource,
		) {
			b.TenantID = 8
		}, "unknown"},
		{"backend_id_mismatch", func(b *types.StorageBackend, _ *types.Knowledge,
			_ *types.StoredResource,
		) {
			b.ID = "other"
		}, "unknown"},
		{"different_root_missing", func(b *types.StorageBackend, _ *types.Knowledge, _ *types.StoredResource) {
			b.Config.PathPrefix = "not-global"
		}, "missing"},
		{"bound_only_present", func(b *types.StorageBackend, k *types.Knowledge, _ *types.StoredResource) {
			b.Config.PathPrefix = "nested/bound"
			k.FilePath = types.BuildStorageBackendPath("bound", "local://7/doc/only.bin")
		}, "present"},
		{"missing_root", func(b *types.StorageBackend, _ *types.Knowledge, _ *types.StoredResource) {
			b.Config.PathPrefix = "absent"
		}, "unknown"},
		{"absolute_prefix", func(b *types.StorageBackend, _ *types.Knowledge, _ *types.StoredResource) {
			b.Config.PathPrefix = "/not-global"
		}, "unknown"},
		{"parent_segment", func(b *types.StorageBackend, _ *types.Knowledge, _ *types.StoredResource) {
			b.Config.PathPrefix = "nested/.."
		}, "unknown"},
		{"invalid_prefix", func(b *types.StorageBackend, _ *types.Knowledge, _ *types.StoredResource) {
			b.Config.PathPrefix = "../outside"
		}, "unknown"},
		{"disabled", func(b *types.StorageBackend, _ *types.Knowledge, _ *types.StoredResource) {
			b.Status = types.StorageBackendStatusDisabled
		}, "unknown"},
		{
			"remote", func(b *types.StorageBackend, _ *types.Knowledge, _ *types.StoredResource) {
				b.Provider = "minio"
			},
			"unknown",
		},
		{"resource", func(_ *types.StorageBackend, k *types.Knowledge, _ *types.StoredResource) {
			k.FilePath = "resource://abcdefghijklmnopqrstuv"
		}, "present"},
		{"resource_tenant_mismatch", func(_ *types.StorageBackend, k *types.Knowledge, r *types.StoredResource) {
			k.FilePath = "resource://abcdefghijklmnopqrstuv"
			r.TenantID = 8
		}, "unknown"},
		{"resource_binding_mismatch", func(_ *types.StorageBackend, k *types.Knowledge, r *types.StoredResource) {
			k.FilePath = "resource://abcdefghijklmnopqrstuv"
			r.StorageBackendID = "other"
		}, "unknown"},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend := types.StorageBackend{
				ID: "bound", TenantID: 7, Provider: "local",
				Status: types.StorageBackendStatusActive,
			}
			k := types.Knowledge{ID: "doc", TenantID: 7, FilePath: physical}
			r := resource
			if test.change != nil {
				test.change(&backend, &k, &r)
			}
			catalog := &resourceCatalog{repo: &reparseMetadataResources{row: &r}}
			repo := &reparseMetadataBackends{row: &backend}
			resolver := &StorageBackendService{repo: repo}
			for _, inner := range []interfaces.FileService{filesvc.NewLocalFileService(root, ""), filesvc.
				NewBackendScopedFileService("bound", filesvc.NewLocalFileService(root, ""))} {
				driver := filesvc.NewResourceCatalogFileService(inner, catalog)
				svc := &knowledgeService{fileSvc: driver, storageResolver: resolver, resourceCatalog: catalog}
				require.Equal(t, test.want, svc.reparseSourceExistence(context.Background(), &k))
			}
		})
	}
}

func TestReparseMetadataNoFallback(t *testing.T) {
	root := t.TempDir()
	t.Setenv("LOCAL_STORAGE_BASE_DIR", root)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "7", "doc"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "7", "doc", "a"), []byte("synthetic"), 0o600))
	path := types.BuildStorageBackendPath("bound", "local://7/doc/a")
	driver := filesvc.NewBackendScopedFileService("bound", filesvc.NewLocalFileService(root, ""))
	require.Equal(t, "present", filesvc.CheckBoundLocalMetadata(context.Background(), driver, path, 7, "doc"))
	for _, mode := range []string{"backend_error", "catalog_error", "typed_nil", "cancelled", "prefix_link"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			k := &types.Knowledge{TenantID: 7, ID: "doc", FilePath: path}
			b := &types.StorageBackend{
				ID: "bound", TenantID: 7, Provider: "local",
				Status: types.StorageBackendStatusActive,
			}
			backend := &reparseMetadataBackends{row: b}
			resources := &reparseMetadataResources{row: &types.StoredResource{
				Handle: "abcdefghijklmnopqrstuv", TenantID: 7, StorageBackendID: "bound", Provider: "local",
				PhysicalPath: path, State: types.ResourceStateActive, Lifecycle: types.ResourceLifecyclePersistent,
			}}
			catalog := NewResourceCatalog(resources)
			resolver := NewStorageBackendServiceWithResources(backend, nil, catalog)
			switch mode {
			case "backend_error":
				backend.err = errors.New("synthetic backend error")
			case "catalog_error":
				k.FilePath = "resource://" + resources.row.Handle
				resources.err = errors.New("synthetic catalog error")
			case "typed_nil":
				resolver = nil
			case "cancelled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			case "prefix_link":
				outside := t.TempDir()
				require.NoError(t, os.MkdirAll(filepath.Join(outside, "7", "doc"), 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(outside, "7", "doc", "a"), []byte("outside"), 0o600))
				require.NoError(t, os.Symlink(outside, filepath.Join(root, "redirect")))
				b.Config.PathPrefix = "redirect"
			}
			svc := &knowledgeService{fileSvc: driver, storageResolver: resolver, resourceCatalog: catalog}
			require.Equal(t, "unknown", svc.reparseSourceExistence(ctx, k))
		})
	}
}

func TestReparseTenantMetadataSQL(t *testing.T) {
	const handle = "abcdefghijklmnopqrstuv"
	root := t.TempDir()
	t.Setenv("LOCAL_STORAGE_BASE_DIR", root)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "bound-root", "7", "doc"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "bound-root", "7", "doc", "a"), []byte("synthetic"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "7", "doc"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "7", "doc", "global-only"), []byte("global"), 0o600))
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	require.NoError(t, db.AutoMigrate(&types.StoredResource{}, &types.StorageBackend{}))
	path := types.BuildStorageBackendPath("bound", "local://7/doc/a")
	require.NoError(t, db.Create(&types.StoredResource{
		Handle: handle, TenantID: 7, StorageBackendID: "bound", Provider: "local", PhysicalPath: path,
		State: types.ResourceStateActive, Lifecycle: types.ResourceLifecyclePersistent, LocationHash: "synthetic",
	}).Error)
	require.NoError(t, db.Exec("INSERT INTO storage_backends (id,tenant_id,name,provider,status,config) VALUES"+
		" (?,?,?,?,?,?)",
		"bound", 7, "local-test", "local", types.StorageBackendStatusActive, `{"path_prefix":"bound-root"}`).Error)
	type query struct {
		sql  string
		args []any
	}
	var queries []query
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:reparse_bindings", func(tx *gorm.DB) {
		queries = append(queries, query{tx.Statement.SQL.String(), append([]any(nil), tx.Statement.Vars...)})
	}))
	catalog := NewResourceCatalog(repository.NewResourceRepository(db))
	resolver := NewStorageBackendServiceWithResources(repository.NewStorageBackendRepository(db), db, catalog)
	svc := &knowledgeService{storageResolver: resolver, resourceCatalog: catalog, fileSvc: reparseNoProvider{}}
	for _, mode := range []string{"current", "global_only", "foreign_resource", "foreign_backend", "invalid_config"} {
		t.Run(mode, func(t *testing.T) {
			queries = nil
			k := &types.Knowledge{TenantID: 7, ID: "doc", FilePath: "resource://" + handle}
			want := "unknown"
			switch mode {
			case "current":
				want = "present"
			case "global_only":
				k.FilePath = types.BuildStorageBackendPath("bound", "local://7/doc/global-only")
				want = "missing"
			case "foreign_resource":
				k.TenantID = 8
			case "foreign_backend":
				k.TenantID, k.FilePath = 8, types.BuildStorageBackendPath("bound", "local://8/doc/a")
			case "invalid_config":
				require.NoError(t, db.Exec("UPDATE storage_backends SET config=? WHERE id=?", `{"path_prefix":null}`,
					"bound").Error)
			}
			got := svc.reparseSourceExistence(context.Background(), k)
			t.Logf("result=%s queries=%d", got, len(queries))
			if mode != "foreign_backend" && mode != "global_only" {
				require.NotEmpty(t, queries)
				require.Contains(t, queries[0].sql, "tenant_id = ? AND handle = ? AND state = ?")
				require.GreaterOrEqual(t, len(queries[0].args), 3)
				require.Equal(t, []any{k.TenantID, handle, types.ResourceStateActive}, queries[0].args[:3])
				queries = queries[1:]
			}
			if mode == "foreign_resource" {
				require.Empty(t, queries)
			} else {
				require.Len(t, queries, 1)
				require.Contains(t, queries[0].sql, "tenant_id = ? AND id = ? AND provider = ? AND status = ?")
				require.GreaterOrEqual(t, len(queries[0].args), 4)
				require.Equal(t, []any{k.TenantID, "bound", "local", types.StorageBackendStatusActive},
					queries[0].args[:4])
			}
			require.Equal(t, want, got)
		})
	}
}

// Any unexpected provider method call panics.
type reparseNoProvider struct{ interfaces.FileService }
