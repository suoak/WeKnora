package file

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// resourceCatalogFileService keeps provider drivers physical-path-only while
// exposing stable resource:// references to the application layer.
type resourceCatalogFileService struct {
	inner                interfaces.FileService
	catalog              interfaces.ResourceCatalog
	externalURL          string
	legacyAliasBackendID string
	legacyAliasProvider  string
}

// NewResourceCatalogFileService decorates a physical FileService with stable
// resource registration and resolution.
func NewResourceCatalogFileService(
	inner interfaces.FileService,
	catalog interfaces.ResourceCatalog,
) interfaces.FileService {
	if inner == nil || catalog == nil {
		return inner
	}
	return &resourceCatalogFileService{
		inner:       inner,
		catalog:     catalog,
		externalURL: strings.TrimRight(strings.TrimSpace(os.Getenv("APP_EXTERNAL_URL")), "/"),
	}
}

func (s *resourceCatalogFileService) CheckConnectivity(ctx context.Context) error {
	return s.inner.CheckConnectivity(ctx)
}

func resourceKind(name string) (string, string) {
	mimeType := mime.TypeByExtension(strings.ToLower(filepath.Ext(name)))
	kind := "file"
	switch {
	case strings.HasPrefix(mimeType, "image/"):
		kind = "image"
	case strings.HasPrefix(mimeType, "audio/"):
		kind = "audio"
	case strings.HasPrefix(mimeType, "video/"):
		kind = "video"
	}
	return kind, mimeType
}

func (s *resourceCatalogFileService) register(
	ctx context.Context,
	physical string,
	tenantID uint64,
	name string,
	size int64,
	temporary bool,
	contentHash string,
	removeOnFailure bool,
) (string, error) {
	kind, mimeType := resourceKind(name)
	ref, err := s.catalog.Register(ctx, tenantID, physical, interfaces.ResourceRegistration{
		Kind:         kind,
		MimeType:     mimeType,
		OriginalName: filepath.Base(name),
		Size:         size,
		ContentHash:  contentHash,
		Temporary:    temporary,
	})
	if err != nil {
		if removeOnFailure {
			_ = s.inner.DeleteFile(ctx, physical)
		}
		return "", fmt.Errorf("register stored resource: %w", err)
	}
	return ref, nil
}

func (s *resourceCatalogFileService) SaveFile(
	ctx context.Context,
	file *multipart.FileHeader,
	tenantID uint64,
	knowledgeID string,
) (string, error) {
	if file == nil {
		return "", fmt.Errorf("file header is required")
	}
	input, err := file.Open()
	if err != nil {
		return "", fmt.Errorf("open source for resource hash: %w", err)
	}
	digest := sha256.New()
	_, hashErr := io.Copy(digest, input)
	closeErr := input.Close()
	if hashErr != nil {
		return "", fmt.Errorf("hash uploaded resource: %w", hashErr)
	}
	if closeErr != nil {
		return "", fmt.Errorf("close uploaded resource: %w", closeErr)
	}
	physical, err := s.inner.SaveFile(ctx, file, tenantID, knowledgeID)
	if err != nil {
		return "", err
	}
	ref, err := s.register(ctx, physical, tenantID, file.Filename, file.Size, false,
		hex.EncodeToString(digest.Sum(nil)), true)
	if err != nil {
		return "", err
	}
	if knowledgeID != "" {
		if err := s.catalog.Bind(ctx, ref, types.ResourceOwnerKnowledge, knowledgeID,
			types.ResourceRelationSourceFile); err != nil {
			_ = s.DeleteFile(ctx, ref)
			return "", fmt.Errorf("bind stored resource: %w", err)
		}
	}
	return ref, nil
}

func (s *resourceCatalogFileService) SaveBytes(
	ctx context.Context,
	data []byte,
	tenantID uint64,
	fileName string,
	temp bool,
) (string, error) {
	physical, err := s.inner.SaveBytes(ctx, data, tenantID, fileName, temp)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return s.register(ctx, physical, tenantID, fileName, int64(len(data)), temp, hex.EncodeToString(sum[:]), true)
}

func (s *resourceCatalogFileService) resolve(ctx context.Context, value string) (string, bool, error) {
	physical, resource, err := s.catalog.ResolvePath(ctx, value)
	return physical, resource != nil, err
}

func (s *resourceCatalogFileService) resolveRead(
	ctx context.Context, value string,
) (string, *types.StoredResource, error) {
	if aliases, ok := s.catalog.(interfaces.RegisteredResourceAliasCatalog); ok {
		resource, err := aliases.ResolveRegisteredResourceAlias(ctx, value)
		if err != nil {
			return "", nil, err
		}
		if resource != nil {
			if !s.matchesExactResourceBackend(resource.StorageBackendID, resource.Provider) {
				return "", nil, ErrLegacyResourceBackendMismatch
			}
			return resource.PhysicalPath, resource, nil
		}
	}
	return s.catalog.ResolvePath(ctx, value)
}

func (s *resourceCatalogFileService) GetFile(ctx context.Context, filePath string) (io.ReadCloser, error) {
	if err := s.checkAssetRead(ctx, filePath); err != nil {
		return nil, err
	}
	physical, _, err := s.resolveRead(ctx, filePath)
	if err != nil {
		return nil, err
	}
	reader, err := s.inner.GetFile(ctx, physical)
	if err != nil {
		return nil, err
	}
	return &assetResourceReader{ReadCloser: reader, check: func() error {
		return s.checkAssetRead(ctx, filePath)
	}}, nil
}

type assetResourceReader struct {
	io.ReadCloser
	check func() error
}

func (r *assetResourceReader) Read(p []byte) (int, error) {
	if err := r.check(); err != nil {
		return 0, err
	}
	n, err := r.ReadCloser.Read(p)
	if denied := r.check(); denied != nil {
		clear(p[:n])
		return 0, denied
	}
	return n, err
}

func (s *resourceCatalogFileService) GetFileURL(ctx context.Context, filePath string) (string, error) {
	if err := s.checkAssetRead(ctx, filePath); err != nil {
		return "", err
	}
	physical, resource, err := s.resolveRead(ctx, filePath)
	if err != nil {
		return "", err
	}
	if resource != nil {
		token, grantErr := s.createAccessGrant(ctx, types.BuildResourcePath(resource.Handle), 2*time.Hour)
		if grantErr != nil {
			return "", grantErr
		}
		return s.externalURL + "/r/" + token, nil
	}
	return s.inner.GetFileURL(ctx, physical)
}

func (s *resourceCatalogFileService) checkAssetRead(ctx context.Context, path string) error {
	if aliases, ok := s.catalog.(interfaces.RegisteredResourceAliasCatalog); ok {
		if _, err := aliases.ResolveRegisteredResourceAlias(ctx, path); err != nil {
			return err
		}
	}
	if guard, ok := s.catalog.(interface {
		CheckAssetResourceRead(context.Context, string) error
	}); ok {
		return guard.CheckAssetResourceRead(ctx, path)
	}
	return nil
}

func (s *resourceCatalogFileService) DeleteFile(ctx context.Context, filePath string) error {
	if guard, ok := s.catalog.(interface {
		DeleteAssetResource(context.Context, string, func(context.Context, string) error) (bool, error)
	}); ok {
		if handled, err := guard.DeleteAssetResource(ctx, filePath, s.inner.DeleteFile); handled || err != nil {
			return err
		}
	}
	if guard, ok := s.catalog.(interface {
		CheckAssetResourceDeletion(context.Context, string) error
	}); ok {
		if err := guard.CheckAssetResourceDeletion(ctx, filePath); err != nil {
			return err
		}
	}
	physical, isResource, err := s.resolve(ctx, filePath)
	if err != nil {
		return err
	}
	if err := s.inner.DeleteFile(ctx, physical); err != nil {
		return err
	}
	if isResource {
		return s.catalog.MarkDeleted(ctx, filePath)
	}
	return nil
}

func (s *resourceCatalogFileService) CopyFile(
	ctx context.Context,
	filePath string,
	tenantID uint64,
	knowledgeID string,
) (string, error) {
	if err := s.checkAssetRead(ctx, filePath); err != nil {
		return "", err
	}
	physical, _, err := s.resolveRead(ctx, filePath)
	if err != nil {
		return "", err
	}
	copied, err := s.inner.CopyFile(ctx, physical, tenantID, knowledgeID)
	if err != nil {
		return "", err
	}
	// Hash the actual destination, rather than trusting optional legacy source
	// metadata. A failed copy verification must never remove a shared source.
	cleanupCopy := func() {
		if copied != physical {
			_ = s.inner.DeleteFile(ctx, copied)
		}
	}
	reader, err := s.inner.GetFile(ctx, copied)
	if err != nil {
		cleanupCopy()
		return "", fmt.Errorf("open copied resource: %w", err)
	}
	digest := sha256.New()
	size, readErr := io.Copy(digest, reader)
	closeErr := reader.Close()
	if readErr != nil {
		cleanupCopy()
		return "", fmt.Errorf("hash copied resource: %w", readErr)
	}
	if closeErr != nil {
		cleanupCopy()
		return "", fmt.Errorf("close copied resource: %w", closeErr)
	}
	if err := s.checkAssetRead(ctx, filePath); err != nil {
		cleanupCopy()
		return "", err
	}
	ref, err := s.register(ctx, copied, tenantID, filepath.Base(physical), size, false,
		hex.EncodeToString(digest.Sum(nil)), copied != physical)
	if err != nil {
		return "", err
	}
	if knowledgeID != "" {
		if err := s.catalog.Bind(ctx, ref, types.ResourceOwnerKnowledge, knowledgeID,
			types.ResourceRelationSourceFile); err != nil {
			if copied != physical {
				_ = s.DeleteFile(ctx, ref)
			}
			return "", fmt.Errorf("bind copied resource: %w", err)
		}
	}
	return ref, nil
}

var _ interfaces.FileService = (*resourceCatalogFileService)(nil)
