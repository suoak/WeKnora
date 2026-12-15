package file

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type catalogStub struct {
	resource    *types.StoredResource
	ref         string
	readErr     error
	grantErr    error
	registerErr error
	bindErr     error
}

func (c *catalogStub) CheckAssetResourceRead(context.Context, string) error { return c.readErr }

func (c *catalogStub) Register(
	_ context.Context,
	tenantID uint64,
	physicalPath string,
	meta interfaces.ResourceRegistration,
) (string, error) {
	if c.registerErr != nil {
		return "", c.registerErr
	}
	c.resource = &types.StoredResource{
		ID:           "resource-1",
		Handle:       "AbCdEfGhIjKlMnOpQrStUv",
		TenantID:     tenantID,
		PhysicalPath: physicalPath,
		OriginalName: meta.OriginalName,
		ContentHash:  meta.ContentHash,
		Size:         meta.Size,
	}
	c.ref = types.BuildResourcePath(c.resource.Handle)
	return c.ref, nil
}

func (c *catalogStub) Resolve(_ context.Context, _ string) (*types.StoredResource, error) {
	return c.resource, nil
}

func (c *catalogStub) ResolvePath(_ context.Context, value string) (string, *types.StoredResource, error) {
	if value == c.ref {
		return c.resource.PhysicalPath, c.resource, nil
	}
	return value, nil, nil
}
func (c *catalogStub) Bind(context.Context, string, string, string, string) error { return c.bindErr }
func (c *catalogStub) MarkDeleted(context.Context, string) error                  { return nil }

func (c *catalogStub) Release(context.Context, string, string, string) (int64, error) {
	return 0, nil
}

func (c *catalogStub) CreateAccessGrant(context.Context, string, time.Duration) (string, error) {
	return "GrantTokenAbCdEfGhIjKl", c.grantErr
}

func (c *catalogStub) ResolveAccessGrant(context.Context, string) (*types.StoredResource, error) {
	return c.resource, nil
}

type physicalFileStub struct {
	savedPath string
	readPath  string
	urlCalls  int
	fileCalls int
}

func (s *physicalFileStub) CheckConnectivity(context.Context) error { return nil }
func (s *physicalFileStub) SaveFile(context.Context, *multipart.FileHeader, uint64, string) (string, error) {
	s.fileCalls++
	return s.savedPath, nil
}

func TestAssetUploadedFileRecordsHashBeforeRegistration(t *testing.T) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", "upload.md")
	require.NoError(t, err)
	const content = "# stable upload bytes\n"
	_, err = io.WriteString(part, content)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	request := httptest.NewRequest("POST", "/", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	require.NoError(t, request.ParseMultipartForm(1<<20))
	t.Cleanup(func() { require.NoError(t, request.MultipartForm.RemoveAll()) })
	inner := &physicalFileStub{savedPath: "local://7/exports/upload.md"}
	catalog := &catalogStub{}
	svc := NewResourceCatalogFileService(inner, catalog)
	_, err = svc.SaveFile(context.Background(), request.MultipartForm.File["file"][0], 7, "")
	require.NoError(t, err)
	digest := sha256.Sum256([]byte(content))
	require.Equal(t, hex.EncodeToString(digest[:]), catalog.resource.ContentHash)
	require.Equal(t, 1, inner.fileCalls)
	_, err = svc.SaveFile(context.Background(), &multipart.FileHeader{Filename: "missing.md"}, 7, "")
	require.Error(t, err)
	require.Equal(t, 1, inner.fileCalls, "unreadable source must fail before storage is written")
}

func (s *physicalFileStub) SaveBytes(context.Context, []byte, uint64, string, bool) (string, error) {
	return s.savedPath, nil
}

func (s *physicalFileStub) GetFile(_ context.Context, path string) (io.ReadCloser, error) {
	s.readPath = path
	return io.NopCloser(strings.NewReader("body")), nil
}

func (s *physicalFileStub) GetFileURL(context.Context, string) (string, error) {
	s.urlCalls++
	return "https://provider.example/native-presigned", nil
}
func (s *physicalFileStub) DeleteFile(context.Context, string) error { return nil }
func (s *physicalFileStub) CopyFile(context.Context, string, uint64, string) (string, error) {
	return s.savedPath, nil
}

func TestAssetCopiedFileRecordsActualDestinationHashAndSize(t *testing.T) {
	inner := &physicalFileStub{savedPath: "local://7/copy/copied.md"}
	catalog := &catalogStub{}
	svc := NewResourceCatalogFileService(inner, catalog)
	_, err := svc.CopyFile(context.Background(), "local://7/source/legacy.md", 7, "copy")
	require.NoError(t, err)
	digest := sha256.Sum256([]byte("body"))
	require.Equal(t, hex.EncodeToString(digest[:]), catalog.resource.ContentHash)
	require.EqualValues(t, 4, catalog.resource.Size)
	require.Equal(t, inner.savedPath, inner.readPath, "hash the destination, including when source Hash was absent")
}

type copyVerificationFailure struct {
	interfaces.FileService
	deleted []string
}

func (s *copyVerificationFailure) GetFile(context.Context, string) (io.ReadCloser, error) {
	return nil, errors.New("copied object unavailable")
}

func (s *copyVerificationFailure) DeleteFile(_ context.Context, path string) error {
	s.deleted = append(s.deleted, path)
	return nil
}

func TestAssetCopyVerificationFailureNeverDeletesSharedSource(t *testing.T) {
	const source = "local://7/source/legacy.md"
	for _, destination := range []string{"local://7/copy/new.md", source} {
		t.Run(destination, func(t *testing.T) {
			inner := &copyVerificationFailure{FileService: &physicalFileStub{savedPath: destination}}
			catalog := &catalogStub{}
			svc := NewResourceCatalogFileService(inner, catalog)
			_, err := svc.CopyFile(context.Background(), source, 7, "copy")
			require.ErrorContains(t, err, "open copied resource")
			require.Nil(t, catalog.resource, "unverified bytes must never be registered")
			if destination == source {
				require.Empty(t, inner.deleted)
			} else {
				require.Equal(t, []string{destination}, inner.deleted)
			}
		})
	}
}

type copyDeleteRecorder struct {
	interfaces.FileService
	deleted []string
}

func (s *copyDeleteRecorder) DeleteFile(_ context.Context, path string) error {
	s.deleted = append(s.deleted, path)
	return nil
}

func TestAssetCopyRegistrationAndBindFailurePreserveSharedSource(t *testing.T) {
	const source = "local://7/source/shared.md"
	for _, stage := range []string{"register", "bind"} {
		t.Run(stage, func(t *testing.T) {
			inner := &copyDeleteRecorder{FileService: &physicalFileStub{savedPath: source}}
			catalog := &catalogStub{}
			if stage == "register" {
				catalog.registerErr = errors.New("registration failed")
			} else {
				catalog.bindErr = errors.New("binding failed")
			}
			svc := NewResourceCatalogFileService(inner, catalog)
			_, err := svc.CopyFile(context.Background(), source, 7, "copy")
			require.Error(t, err)
			require.Empty(t, inner.deleted, "a failed no-op copy must never destroy the pre-existing source")
		})
	}
}

func TestAssetResourceReadsStopAfterTrash(t *testing.T) {
	inner := &physicalFileStub{savedPath: "local://7/exports/a.png"}
	catalog := &catalogStub{}
	svc := NewResourceCatalogFileService(inner, catalog)
	ref, err := svc.SaveBytes(context.Background(), []byte("image"), 7, "a.png", false)
	require.NoError(t, err)
	reader, err := svc.GetFile(context.Background(), ref)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	catalog.readErr = types.ErrAssetNotVisible
	n, err := reader.Read(make([]byte, 32))
	require.Zero(t, n)
	require.ErrorIs(t, err, types.ErrAssetNotVisible)
	for _, path := range []string{ref, inner.savedPath} {
		_, err = svc.GetFile(context.Background(), path)
		require.ErrorIs(t, err, types.ErrAssetNotVisible)
		_, err = svc.GetFileURL(context.Background(), path)
		require.ErrorIs(t, err, types.ErrAssetNotVisible)
		_, err = svc.CopyFile(context.Background(), path, 7, "copy")
		require.ErrorIs(t, err, types.ErrAssetNotVisible)
	}
}

func TestResourceCatalogFileServiceReturnsReferenceAndResolvesReads(t *testing.T) {
	inner := &physicalFileStub{savedPath: "local://7/exports/a.png"}
	catalog := &catalogStub{}
	svc := NewResourceCatalogFileService(inner, catalog)

	ref, err := svc.SaveBytes(context.Background(), []byte("image"), 7, "a.png", false)
	require.NoError(t, err)
	require.Equal(t, "resource://AbCdEfGhIjKlMnOpQrStUv", ref)
	reader, err := svc.GetFile(context.Background(), ref)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Equal(t, inner.savedPath, inner.readPath)
}

func TestResourceCatalogFileServiceReturnsShortExternalGrantURL(t *testing.T) {
	t.Setenv("APP_EXTERNAL_URL", "https://weknora.example.com/")
	inner := &physicalFileStub{savedPath: "local://7/exports/a.png"}
	catalog := &catalogStub{}
	svc := NewResourceCatalogFileService(inner, catalog)

	ref, err := svc.SaveBytes(context.Background(), []byte("image"), 7, "a.png", false)
	require.NoError(t, err)
	externalURL, err := svc.GetFileURL(context.Background(), ref)
	require.NoError(t, err)
	require.Equal(t, "https://weknora.example.com/r/GrantTokenAbCdEfGhIjKl", externalURL)
}

func TestAssetRegisteredURLNeverFallsBackToProviderWithoutExternalBase(t *testing.T) {
	t.Setenv("APP_EXTERNAL_URL", "")
	inner := &physicalFileStub{savedPath: "local://7/exports/a.png"}
	catalog := &catalogStub{}
	svc := NewResourceCatalogFileService(inner, catalog)
	ref, err := svc.SaveBytes(context.Background(), []byte("image"), 7, "a.png", false)
	require.NoError(t, err)
	url, err := svc.GetFileURL(context.Background(), ref)
	require.NoError(t, err)
	require.Equal(t, "/r/GrantTokenAbCdEfGhIjKl", url)
	require.Zero(t, inner.urlCalls)
	catalog.grantErr = types.ErrAssetNotVisible
	_, err = svc.GetFileURL(context.Background(), ref)
	require.ErrorIs(t, err, types.ErrAssetNotVisible)
	require.Zero(t, inner.urlCalls, "failed authority must never fall back to a native provider URL")
}
