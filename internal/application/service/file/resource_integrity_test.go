package file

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

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type integrityFacts struct{ batch access.ResourceAccessBatch }

func (f *integrityFacts) LoadResourceAccessBatch(
	_ context.Context, _ types.ResourceOperation, _ []access.ResourceRef,
) (*access.ResourceAccessBatch, error) {
	return &f.batch, nil
}

type integrityCatalog struct {
	catalogStub
	bound bool
	ref   access.ResourceRef
}

func (c *integrityCatalog) CheckKnowledgeResourceBinding(
	_ context.Context, tenant uint64, kb, knowledge, resource string,
) (bool, error) {
	return c.bound && tenant == c.ref.TenantID && kb == c.ref.KBID &&
		knowledge == c.ref.KnowledgeID && resource == c.resource.ID, nil
}

type integrityPhysical struct {
	physicalFileStub
	data     string
	after    func()
	closeErr error
	reads    int
}

func (p *integrityPhysical) GetFile(context.Context, string) (io.ReadCloser, error) {
	p.reads++
	return &integrityStream{Reader: strings.NewReader(p.data), physical: p}, nil
}

type integrityStream struct {
	*strings.Reader
	physical *integrityPhysical
}

func (r *integrityStream) Close() error {
	if r.physical.after != nil {
		r.physical.after()
	}
	return r.physical.closeErr
}

func integrityFixture(t *testing.T) (
	context.Context, *resourceCatalogFileService, *access.ResourceAuthorizer,
	*integrityFacts, *integrityCatalog, *integrityPhysical,
) {
	t.Helper()
	caller := types.Caller{UserID: "employee", TenantID: 7, Role: types.TenantRoleAdmin}
	principal := types.Principal{Type: types.PrincipalWebUser, ID: caller.UserID}
	ctx := types.WithPrincipal(types.WithCaller(context.Background(), caller), principal)
	ref := access.ResourceRef{TenantID: 7, KBID: "kb", KnowledgeID: "document"}
	facts := &integrityFacts{batch: access.ResourceAccessBatch{
		Caller: caller, Principal: principal,
		Facts: []access.ResourceAccessFacts{{
			ResourceRef: ref, Versions: access.ResourceAccessVersions{Content: "version-1"}, ACLMode: "inherit",
			BoundaryAllowed: true, BaseAllowed: true, SourceAllowed: true, ProtectionAllowed: true,
			Lifecycle: assetlifecycle.Active, ValidUntil: time.Now().Add(time.Minute),
		}},
	}}
	physical := &integrityPhysical{data: "# immutable original\n00123\n"}
	sum := sha256.Sum256([]byte(physical.data))
	catalog := &integrityCatalog{bound: true, ref: ref, catalogStub: catalogStub{resource: &types.StoredResource{
		ID: "resource", Handle: "AbCdEfGhIjKlMnOpQrStUv", TenantID: 7,
		StorageBackendID: "backend", Provider: "local",
		PhysicalPath: types.BuildStorageBackendPath("backend", "local://7/original.md"),
		Size:         int64(len(physical.data)), ContentHash: hex.EncodeToString(sum[:]),
		State: types.ResourceStateActive, Lifecycle: types.ResourceLifecyclePersistent,
	}}}
	service := &resourceCatalogFileService{inner: NewBackendScopedFileService("backend", physical), catalog: catalog}
	return ctx, service, access.NewResourceAuthorizer(facts), facts, catalog, physical
}

func TestAssetIntegrityUsesBoundStorageAndKeepsRestoreReadClosed(t *testing.T) {
	ctx, service, authorizer, facts, catalog, physical := integrityFixture(t)
	ref := catalog.ref
	reference := types.BuildResourcePath(catalog.resource.Handle)
	grant, err := authorizer.AuthorizeBatch(ctx, types.ResourceTrash, []access.ResourceRef{ref})
	require.NoError(t, err)
	receipt, err := service.VerifyAssetResource(ctx, grant, types.ResourceTrash, ref, reference, nil)
	require.NoError(t, err)
	require.Equal(t, catalog.resource.ContentHash, receipt.SHA256)
	require.Equal(t, catalog.resource.Size, receipt.Size)
	facts.batch.Facts[0].Lifecycle = assetlifecycle.Trashed
	facts.batch.Facts[0].Versions.Lifecycle++
	grant, err = authorizer.AuthorizeBatch(ctx, types.ResourceRestore, []access.ResourceRef{ref})
	require.NoError(t, err)
	catalog.readErr = types.ErrAssetNotVisible
	_, err = service.GetFile(ctx, reference)
	require.Error(t, err, "normal body reads remain closed during restoration")
	actual, err := service.VerifyAssetResource(ctx, grant, types.ResourceRestore, ref, reference, &receipt)
	require.NoError(t, err)
	require.Equal(t, receipt, actual)
	require.Equal(t, 2, physical.reads)
	require.Error(t, grant.RequireResource(ctx, types.ResourceDownload, ref))
}

func TestAssetIntegrityRejectsForgedScopeAndWrongBackendBeforeIO(t *testing.T) {
	for _, scenario := range []string{"grant", "binding", "backend", "temporary", "path", "tenant"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, service, authorizer, _, catalog, physical := integrityFixture(t)
			grant, err := authorizer.AuthorizeBatch(ctx, types.ResourceTrash, []access.ResourceRef{catalog.ref})
			require.NoError(t, err)
			switch scenario {
			case "grant":
				grant = &access.ResourceGrant{}
			case "binding":
				catalog.bound = false
			case "backend":
				service.inner = NewBackendScopedFileService("other", physical)
			case "temporary":
				catalog.resource.Lifecycle = types.ResourceLifecycleTemporary
			case "path":
				catalog.resource.PhysicalPath = "s3://foreign/original.md"
			case "tenant":
				catalog.resource.TenantID++
			}
			receipt, err := service.VerifyAssetResource(ctx, grant, types.ResourceTrash,
				catalog.ref, types.BuildResourcePath(catalog.resource.Handle), nil)
			require.Error(t, err)
			require.Empty(t, receipt)
			require.Zero(t, physical.reads)
		})
	}
}

func TestAssetIntegrityLegacyPhysicalPathRequiresPinnedBackend(t *testing.T) {
	ctx, service, authorizer, _, catalog, physical := integrityFixture(t)
	catalog.resource.PhysicalPath = "local://7/original.md"
	grant, err := authorizer.AuthorizeBatch(ctx, types.ResourceTrash, []access.ResourceRef{catalog.ref})
	require.NoError(t, err)
	receipt, err := service.VerifyAssetResource(ctx, grant, types.ResourceTrash,
		catalog.ref, types.BuildResourcePath(catalog.resource.Handle), nil)
	require.NoError(t, err)
	require.Equal(t, catalog.resource.ContentHash, receipt.SHA256)
	require.Equal(t, 1, physical.reads)
	catalog.resource.StorageBackendID = ""
	_, err = service.VerifyAssetResource(ctx, grant, types.ResourceTrash,
		catalog.ref, types.BuildResourcePath(catalog.resource.Handle), nil)
	require.Error(t, err, "legacy paths cannot fall back to a default storage backend")
	require.Equal(t, 1, physical.reads)
}

func TestAssetIntegrityRejectsRevocationStorageChangeAndBrokenBytes(t *testing.T) {
	for _, scenario := range []string{"revoked", "moved", "binding", "corrupt", "close", "cancel"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, service, authorizer, facts, catalog, physical := integrityFixture(t)
			grant, err := authorizer.AuthorizeBatch(ctx, types.ResourceTrash, []access.ResourceRef{catalog.ref})
			require.NoError(t, err)
			switch scenario {
			case "revoked":
				physical.after = func() { facts.batch.Facts[0].Versions.ACL++ }
			case "moved":
				physical.after = func() { catalog.resource.PhysicalPath += ".replaced" }
			case "binding":
				physical.after = func() { catalog.bound = false }
			case "corrupt":
				physical.data = "changed original"
			case "close":
				physical.closeErr = errors.New("storage close failed")
			case "cancel":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				physical.after = cancel
			}
			receipt, err := service.VerifyAssetResource(ctx, grant, types.ResourceTrash,
				catalog.ref, types.BuildResourcePath(catalog.resource.Handle), nil)
			require.Error(t, err)
			require.Empty(t, receipt, "failed verification cannot produce a retention receipt")
		})
	}
}

func TestAssetIntegrityRestoreRequiresPersistedManifest(t *testing.T) {
	ctx, service, authorizer, facts, catalog, _ := integrityFixture(t)
	facts.batch.Facts[0].Lifecycle = assetlifecycle.Trashed
	grant, err := authorizer.AuthorizeBatch(ctx, types.ResourceRestore, []access.ResourceRef{catalog.ref})
	require.NoError(t, err)
	reference := types.BuildResourcePath(catalog.resource.Handle)
	_, err = service.VerifyAssetResource(ctx, grant, types.ResourceRestore, catalog.ref, reference, nil)
	require.ErrorIs(t, err, recycle.ErrIncomplete)
	expected := recycle.ResourceReceipt{ID: "resource", Size: catalog.resource.Size, SHA256: strings.Repeat("0", 64)}
	// Even legacy catalog rows without a hash must match the retained manifest.
	catalog.resource.ContentHash = ""
	_, err = service.VerifyAssetResource(ctx, grant, types.ResourceRestore, catalog.ref, reference, &expected)
	require.ErrorIs(t, err, recycle.ErrIncomplete)
}

func TestAssetIntegrityReadsOriginalFormatsFromLocalBackend(t *testing.T) {
	for _, format := range []string{"docx", "pdf", "xlsx", "markdown"} {
		t.Run(format, func(t *testing.T) {
			ctx, service, authorizer, facts, catalog, _ := integrityFixture(t)
			var data []byte
			var err error
			switch format {
			case "markdown":
				data = []byte("# retained\n00123 | 12.50%\n")
			default:
				name := "text." + format
				if format == "xlsx" {
					name = "sheet.xlsx"
				}
				fixtureRoot := "../../../infrastructure/docparser/anydoc/testdata/upstream"
				data, err = os.ReadFile(filepath.Join(fixtureRoot, format, name))
				require.NoError(t, err)
			}
			service.inner = NewBackendScopedFileService("backend", NewLocalFileService(t.TempDir(), ""))
			path, err := service.inner.SaveBytes(ctx, data, 7, "original."+format, false)
			require.NoError(t, err)
			sum := sha256.Sum256(data)
			catalog.resource.PhysicalPath = path
			catalog.resource.Size = int64(len(data))
			catalog.resource.ContentHash = hex.EncodeToString(sum[:])
			grant, err := authorizer.AuthorizeBatch(ctx, types.ResourceTrash, []access.ResourceRef{catalog.ref})
			require.NoError(t, err)
			reference := types.BuildResourcePath(catalog.resource.Handle)
			receipt, err := service.VerifyAssetResource(ctx, grant, types.ResourceTrash, catalog.ref, reference, nil)
			require.NoError(t, err)
			require.Equal(t, catalog.resource.ContentHash, receipt.SHA256)
			facts.batch.Facts[0].Lifecycle = assetlifecycle.Trashed
			catalog.readErr = types.ErrAssetNotVisible
			grant, err = authorizer.AuthorizeBatch(ctx, types.ResourceRestore, []access.ResourceRef{catalog.ref})
			require.NoError(t, err)
			actual, err := service.VerifyAssetResource(
				ctx, grant, types.ResourceRestore, catalog.ref, reference, &receipt)
			require.NoError(t, err)
			require.Equal(t, receipt, actual)
			reader, err := service.inner.GetFile(ctx, path)
			require.NoError(t, err)
			after, err := io.ReadAll(reader)
			require.NoError(t, err)
			require.NoError(t, reader.Close())
			require.Equal(t, data, after, "integrity checks must not modify the original object")
		})
	}
}
