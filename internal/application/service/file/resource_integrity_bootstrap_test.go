package file

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type bootstrapCatalogStub struct {
	catalogStub
	bootstrapCalled bool
	createCalled    bool
	hashResult      string
	sizeResult      int64
	hashErr         error
	token           string
}

func (c *bootstrapCatalogStub) CreateAccessGrant(ctx context.Context, ref string, ttl time.Duration) (string, error) {
	c.createCalled = true
	return c.catalogStub.CreateAccessGrant(ctx, ref, ttl)
}

func (c *bootstrapCatalogStub) CreateAccessGrantWithLegacyHashInit(
	ctx context.Context,
	reference string,
	ttl time.Duration,
	hashFn interfaces.ResourceContentHasher,
) (string, error) {
	c.bootstrapCalled = true
	if c.resource != nil && c.resource.ContentHash == "" && hashFn != nil {
		snapshot := *c.resource
		h, sz, err := hashFn(ctx, &snapshot)
		c.hashResult = h
		c.sizeResult = sz
		c.hashErr = err
		if err != nil {
			return "", err
		}
		c.resource.ContentHash = h
		c.resource.Size = sz
	}
	if c.grantErr != nil {
		return "", c.grantErr
	}
	if c.token != "" {
		return c.token, nil
	}
	return "GrantTokenAbCdEfGhIjKl", nil
}

type legacyHashPhysicalStub struct {
	physicalFileStub
	data     string
	reads    int
	closeErr error
	onRead   func()
}

func (p *legacyHashPhysicalStub) GetFile(_ context.Context, path string) (io.ReadCloser, error) {
	p.reads++
	p.readPath = path
	return &legacyHashReadCloser{Reader: strings.NewReader(p.data), parent: p}, nil
}

type legacyHashReadCloser struct {
	*strings.Reader
	parent *legacyHashPhysicalStub
}

func (r *legacyHashReadCloser) Read(b []byte) (int, error) {
	if r.parent.onRead != nil {
		r.parent.onRead()
	}
	return r.Reader.Read(b)
}

func (r *legacyHashReadCloser) Close() error {
	return r.parent.closeErr
}

func TestResourceCatalogFileServiceGetFileURLInvokesLegacyHashBootstrap(t *testing.T) {
	t.Setenv("APP_EXTERNAL_URL", "https://weknora.example.com")
	body := "legacy-message-attachment-bytes"
	physical := &legacyHashPhysicalStub{data: body}
	resource := &types.StoredResource{
		ID:               "res-legacy-1",
		Handle:           "AbCdEfGhIjKlMnOpQrStUv",
		TenantID:         7,
		StorageBackendID: "backend-archive",
		Provider:         "local",
		PhysicalPath:     types.BuildStorageBackendPath("backend-archive", "local://7/exports/msg.png"),
		State:            types.ResourceStateActive,
		Lifecycle:        types.ResourceLifecyclePersistent,
	}
	ref := types.BuildResourcePath(resource.Handle)
	catalog := &bootstrapCatalogStub{
		catalogStub: catalogStub{resource: resource, ref: ref},
		token:       "PinnedGrantToken123456",
	}
	svc := NewResourceCatalogFileService(NewBackendScopedFileService("backend-archive", physical), catalog)

	gotURL, err := svc.GetFileURL(context.Background(), ref)
	require.NoError(t, err)
	require.Equal(t, "https://weknora.example.com/r/PinnedGrantToken123456", gotURL)
	require.True(t, catalog.bootstrapCalled)
	require.False(t, catalog.createCalled)
	require.Equal(t, 1, physical.reads)
	require.Equal(t, "local://7/exports/msg.png", physical.readPath)

	sum := sha256.Sum256([]byte(body))
	require.Equal(t, hex.EncodeToString(sum[:]), catalog.hashResult)
	require.EqualValues(t, len(body), catalog.sizeResult)

	// Normal pre-hashed path must not re-read physical storage.
	gotURL, err = svc.GetFileURL(context.Background(), ref)
	require.NoError(t, err)
	require.Equal(t, "https://weknora.example.com/r/PinnedGrantToken123456", gotURL)
	require.Equal(t, 1, physical.reads, "already-hashed resource must not trigger physical reads")
}

func TestHashLegacyResourceRejectsDummyMismatchedBackendSizeAndCancel(t *testing.T) {
	const handle = "AbCdEfGhIjKlMnOpQrStUv"
	ref := types.BuildResourcePath(handle)

	t.Run("dummy_driver_rejected_before_io", func(t *testing.T) {
		res := &types.StoredResource{
			ID: "r1", Handle: handle, TenantID: 7, Provider: "local",
			PhysicalPath: "local://7/a.png", State: types.ResourceStateActive,
		}
		catalog := &bootstrapCatalogStub{catalogStub: catalogStub{resource: res, ref: ref}}
		svc := NewResourceCatalogFileService(NewDummyFileService(), catalog)
		_, err := svc.GetFileURL(context.Background(), ref)
		require.ErrorIs(t, err, ErrLegacyResourceBackendMismatch)
	})

	t.Run("dummy_provider_rejected_before_io", func(t *testing.T) {
		physical := &legacyHashPhysicalStub{data: "bytes"}
		res := &types.StoredResource{
			ID: "r2", Handle: handle, TenantID: 7, Provider: "dummy",
			PhysicalPath: "dummy://7/a.png", State: types.ResourceStateActive,
		}
		catalog := &bootstrapCatalogStub{catalogStub: catalogStub{resource: res, ref: ref}}
		svc := NewResourceCatalogFileService(physical, catalog)
		_, err := svc.GetFileURL(context.Background(), ref)
		require.ErrorIs(t, err, ErrLegacyResourceBackendMismatch)
		require.Zero(t, physical.reads)
	})

	t.Run("backend_id_mismatch_rejected_before_io", func(t *testing.T) {
		physical := &legacyHashPhysicalStub{data: "bytes"}
		res := &types.StoredResource{
			ID: "r3", Handle: handle, TenantID: 7, StorageBackendID: "backend-origin",
			Provider: "local", PhysicalPath: "storage://backend-origin/local://7/a.png",
			State: types.ResourceStateActive,
		}
		catalog := &bootstrapCatalogStub{catalogStub: catalogStub{resource: res, ref: ref}}
		svc := NewResourceCatalogFileService(NewBackendScopedFileService("backend-default", physical), catalog)
		_, err := svc.GetFileURL(context.Background(), ref)
		require.ErrorIs(t, err, ErrLegacyResourceBackendMismatch)
		require.Zero(t, physical.reads)
	})

	t.Run("unscoped_driver_rejected_for_backend_pinned_resource", func(t *testing.T) {
		physical := &legacyHashPhysicalStub{data: "bytes"}
		res := &types.StoredResource{
			ID: "r4", Handle: handle, TenantID: 7, StorageBackendID: "backend-origin",
			Provider: "local", PhysicalPath: "storage://backend-origin/local://7/a.png",
			State: types.ResourceStateActive,
		}
		catalog := &bootstrapCatalogStub{catalogStub: catalogStub{resource: res, ref: ref}}
		svc := NewResourceCatalogFileService(physical, catalog)
		_, err := svc.GetFileURL(context.Background(), ref)
		require.ErrorIs(t, err, ErrLegacyResourceBackendMismatch)
		require.Zero(t, physical.reads)
	})

	t.Run("unverified_default_backend_rejected_for_empty_backend_id", func(t *testing.T) {
		physical := &legacyHashPhysicalStub{data: "bytes"}
		res := &types.StoredResource{
			ID: "r5", Handle: handle, TenantID: 7, StorageBackendID: "",
			Provider: "local", PhysicalPath: "local://7/a.png", State: types.ResourceStateActive,
		}
		catalog := &bootstrapCatalogStub{catalogStub: catalogStub{resource: res, ref: ref}}
		svc := NewResourceCatalogFileService(NewBackendScopedFileService("new-default", physical), catalog)
		_, err := svc.GetFileURL(context.Background(), ref)
		require.ErrorIs(t, err, ErrLegacyResourceBackendMismatch)
		require.Zero(t, physical.reads)

		// Marking as explicitly verified legacy alias allows hashing the exact alias.
		verified := WithVerifiedLegacyAlias(svc, "new-default", "local")
		gotURL, err := verified.GetFileURL(context.Background(), ref)
		require.NoError(t, err)
		require.Contains(t, gotURL, "/r/")
		require.Equal(t, 1, physical.reads)
	})

	t.Run("direct_unscoped_default_rejected_for_empty_backend_id", func(t *testing.T) {
		physical := &legacyHashPhysicalStub{data: "wrong-default"}
		res := &types.StoredResource{
			ID: "r5b", Handle: handle, TenantID: 7, StorageBackendID: "",
			Provider: "local", PhysicalPath: "local://7/a.png",
			Size: int64(len("wrong-default")), State: types.ResourceStateActive,
		}
		catalog := &bootstrapCatalogStub{catalogStub: catalogStub{resource: res, ref: ref}}

		for _, directSvc := range []interfaces.FileService{
			NewResourceCatalogFileService(physical, catalog),
			NewResourceCatalogFileService(NewLocalFileService(t.TempDir(), ""), catalog),
		} {
			_, err := directSvc.GetFileURL(context.Background(), ref)
			require.ErrorIs(t, err, ErrLegacyResourceBackendMismatch)
			require.Zero(t, physical.reads, "direct unscoped default must fail before physical I/O")
			require.Empty(t, res.ContentHash)
		}

		// Already-hashed normal resources still work on direct default FileService.
		res.ContentHash = strings.Repeat("b", 64)
		gotURL, err := NewResourceCatalogFileService(physical, catalog).GetFileURL(context.Background(), ref)
		require.NoError(t, err)
		require.Contains(t, gotURL, "/r/")
		require.Zero(t, physical.reads)
	})

	t.Run("concrete_provider_mismatch_rejected_before_io", func(t *testing.T) {
		res := &types.StoredResource{
			ID: "r6", Handle: handle, TenantID: 7, StorageBackendID: "",
			Provider: "minio", PhysicalPath: "minio://bucket/7/a.png", State: types.ResourceStateActive,
		}
		catalog := &bootstrapCatalogStub{catalogStub: catalogStub{resource: res, ref: ref}}
		svc := NewResourceCatalogFileService(NewLocalFileService(t.TempDir(), ""), catalog)
		_, err := svc.GetFileURL(context.Background(), ref)
		require.ErrorIs(t, err, ErrLegacyResourceBackendMismatch)
	})

	t.Run("size_mismatch_rejected", func(t *testing.T) {
		physical := &legacyHashPhysicalStub{data: "short"}
		res := &types.StoredResource{
			ID: "r7", Handle: handle, TenantID: 7, StorageBackendID: "backend-1",
			Provider: "local", PhysicalPath: "storage://backend-1/local://7/a.png",
			Size: 999, State: types.ResourceStateActive,
		}
		catalog := &bootstrapCatalogStub{catalogStub: catalogStub{resource: res, ref: ref}}
		svc := NewResourceCatalogFileService(NewBackendScopedFileService("backend-1", physical), catalog)
		_, err := svc.GetFileURL(context.Background(), ref)
		require.ErrorIs(t, err, ErrLegacyResourceSizeMismatch)
		require.Empty(t, res.ContentHash)
	})

	t.Run("close_error_rejected", func(t *testing.T) {
		physical := &legacyHashPhysicalStub{data: "bytes", closeErr: errors.New("close failed")}
		res := &types.StoredResource{
			ID: "r8", Handle: handle, TenantID: 7, StorageBackendID: "backend-1",
			Provider: "local", PhysicalPath: "storage://backend-1/local://7/a.png",
			State: types.ResourceStateActive,
		}
		catalog := &bootstrapCatalogStub{catalogStub: catalogStub{resource: res, ref: ref}}
		svc := NewResourceCatalogFileService(NewBackendScopedFileService("backend-1", physical), catalog)
		_, err := svc.GetFileURL(context.Background(), ref)
		require.ErrorContains(t, err, "close failed")
		require.Empty(t, res.ContentHash)
	})

	t.Run("canceled_read_rejected", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		physical := &legacyHashPhysicalStub{data: "bytes", onRead: cancel}
		res := &types.StoredResource{
			ID: "r9", Handle: handle, TenantID: 7, StorageBackendID: "backend-1",
			Provider: "local", PhysicalPath: "storage://backend-1/local://7/a.png",
			State: types.ResourceStateActive,
		}
		catalog := &bootstrapCatalogStub{catalogStub: catalogStub{resource: res, ref: ref}}
		svc := NewResourceCatalogFileService(NewBackendScopedFileService("backend-1", physical), catalog)
		_, err := svc.GetFileURL(ctx, ref)
		require.ErrorIs(t, err, context.Canceled)
		require.Empty(t, res.ContentHash)
	})

	t.Run("expired_resource_rejected_before_io", func(t *testing.T) {
		past := time.Now().UTC().Add(-time.Minute)
		physical := &legacyHashPhysicalStub{data: "bytes"}
		res := &types.StoredResource{
			ID: "r10", Handle: handle, TenantID: 7, StorageBackendID: "backend-1",
			Provider: "local", PhysicalPath: "storage://backend-1/local://7/a.png",
			ExpiresAt: &past, State: types.ResourceStateActive,
		}
		catalog := &bootstrapCatalogStub{catalogStub: catalogStub{resource: res, ref: ref}}
		svc := NewResourceCatalogFileService(NewBackendScopedFileService("backend-1", physical), catalog)
		_, err := svc.GetFileURL(context.Background(), ref)
		require.ErrorIs(t, err, ErrLegacyResourceBackendMismatch)
		require.Zero(t, physical.reads)
	})
}
