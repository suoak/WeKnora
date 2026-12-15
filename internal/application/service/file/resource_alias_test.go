package file

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type aliasCatalogStub struct {
	*catalogStub
	aliasErr       error
	grantReference string
}

func (c *aliasCatalogStub) ResolveRegisteredResourceAlias(
	_ context.Context, value string,
) (*types.StoredResource, error) {
	if value == "local://7/source.png" || value == c.resource.PhysicalPath {
		return c.resource, c.aliasErr
	}
	return nil, nil
}

func (c *aliasCatalogStub) CreateAccessGrant(_ context.Context, ref string, _ time.Duration) (string, error) {
	c.grantReference = ref
	return "canonical-grant", c.grantErr
}

func TestRegisteredAliasURLAndCurrentReads(t *testing.T) {
	t.Setenv("APP_EXTERNAL_URL", "")
	ctx := context.Background()
	resource := &types.StoredResource{
		ID: "asset", Handle: "AbCdEfGhIjKlMnOpQrStUv", TenantID: 7,
		StorageBackendID: "backend-a", Provider: "local", PhysicalPath: "storage://backend-a/local://7/source.png",
	}
	catalog := &aliasCatalogStub{catalogStub: &catalogStub{resource: resource}}
	inner := &physicalFileStub{savedPath: "local://7/copied.png"}
	svc := NewResourceCatalogFileService(NewBackendScopedFileService("backend-a", inner), catalog)
	for _, alias := range []string{"local://7/source.png", resource.PhysicalPath} {
		url, err := svc.GetFileURL(ctx, alias)
		require.NoError(t, err)
		require.Equal(t, "/r/canonical-grant", url)
		require.Equal(t, types.BuildResourcePath(resource.Handle), catalog.grantReference)
		require.Zero(t, inner.urlCalls)
	}
	reader, err := svc.GetFile(ctx, "local://7/source.png")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	require.Equal(t, "local://7/source.png", inner.readPath)
	// A retained physical object does not retain the caller's old authority.
	catalog.aliasErr = errors.New("owner revoked")
	_, err = io.ReadAll(reader)
	require.ErrorContains(t, err, "owner revoked")
	_, err = svc.GetFile(ctx, "local://7/source.png")
	require.ErrorContains(t, err, "owner revoked")
	_, err = svc.CopyFile(ctx, "local://7/source.png", 7, "")
	require.ErrorContains(t, err, "owner revoked")
	_, err = svc.GetFileURL(ctx, "local://7/source.png")
	require.ErrorContains(t, err, "owner revoked")
	require.Zero(t, inner.urlCalls)
}

func TestRegisteredAliasRequiresPinnedBackendAndRawCompatibility(t *testing.T) {
	resource := &types.StoredResource{
		Handle: "AbCdEfGhIjKlMnOpQrStUv", StorageBackendID: "backend-a",
		Provider: "local", PhysicalPath: "storage://backend-a/local://7/source.png",
	}
	catalog := &aliasCatalogStub{catalogStub: &catalogStub{resource: resource}}
	for _, backend := range []string{"", "backend-b"} {
		inner := &physicalFileStub{}
		var svcInner interfaces.FileService = inner
		if backend != "" {
			svcInner = NewBackendScopedFileService(backend, inner)
		}
		svc := NewResourceCatalogFileService(svcInner, catalog)
		_, err := svc.GetFile(context.Background(), "local://7/source.png")
		require.ErrorIs(t, err, ErrLegacyResourceBackendMismatch)
		require.Empty(t, inner.readPath)
		url, err := svc.GetFileURL(context.Background(), "local://7/unregistered.png")
		require.NoError(t, err)
		require.Equal(t, "https://provider.example/native-presigned", url)
		require.Equal(t, 1, inner.urlCalls)
	}
}
