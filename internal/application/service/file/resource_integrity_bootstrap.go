package file

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

var (
	// ErrLegacyResourceBackendMismatch indicates that the current FileService
	// does not match the resource's exact stored backend/provider or is dummy.
	ErrLegacyResourceBackendMismatch = errors.New("storage backend does not match stored resource")
	// ErrLegacyResourceSizeMismatch indicates that streamed physical bytes did
	// not match the resource's recorded non-zero size.
	ErrLegacyResourceSizeMismatch = errors.New("physical resource size does not match catalog metadata")
)

// ResourceCatalog returns the underlying catalog wrapped by this FileService.
func (s *resourceCatalogFileService) ResourceCatalog() interfaces.ResourceCatalog {
	if s == nil {
		return nil
	}
	return s.catalog
}

// WithVerifiedLegacyAlias marks a catalog-wrapped backend-scoped FileService as
// an explicitly verified legacy-alias backend for resources whose stored
// storage_backend_id is empty. Non-alias default backends must never be marked.
func WithVerifiedLegacyAlias(
	svc interfaces.FileService,
	backendID, provider string,
) interfaces.FileService {
	wrapped, ok := svc.(*resourceCatalogFileService)
	if !ok || wrapped == nil {
		return svc
	}
	backendID = strings.TrimSpace(backendID)
	provider = strings.ToLower(strings.TrimSpace(provider))
	if backendID == "" || provider == "" || provider == "dummy" {
		return svc
	}
	clone := *wrapped
	clone.legacyAliasBackendID = backendID
	clone.legacyAliasProvider = provider
	return &clone
}

func (s *resourceCatalogFileService) createAccessGrant(
	ctx context.Context,
	reference string,
	ttl time.Duration,
) (string, error) {
	if bootstrap, ok := s.catalog.(interfaces.LegacyResourceGrantCatalog); ok {
		return bootstrap.CreateAccessGrantWithLegacyHashInit(ctx, reference, ttl, s.hashLegacyResource)
	}
	return s.catalog.CreateAccessGrant(ctx, reference, ttl)
}

func (s *resourceCatalogFileService) hashLegacyResource(
	ctx context.Context,
	resource *types.StoredResource,
) (string, int64, error) {
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	if s == nil || s.inner == nil || resource == nil || resource.ID == "" || resource.TenantID == 0 ||
		resource.State != types.ResourceStateActive || resource.DeletedAt.Valid ||
		resource.ContentHash != "" || resource.Size < 0 {
		return "", 0, ErrLegacyResourceBackendMismatch
	}
	if resource.ExpiresAt != nil && !resource.ExpiresAt.After(time.Now().UTC()) {
		return "", 0, ErrLegacyResourceBackendMismatch
	}
	provider := strings.ToLower(strings.TrimSpace(resource.Provider))
	if provider == "" || provider == "dummy" || strings.TrimSpace(resource.PhysicalPath) == "" {
		return "", 0, ErrLegacyResourceBackendMismatch
	}
	pathBackendID, innerPath, scoped := types.ParseStorageBackendPath(resource.PhysicalPath)
	if scoped {
		if pathBackendID != resource.StorageBackendID {
			return "", 0, ErrLegacyResourceBackendMismatch
		}
	} else {
		innerPath = resource.PhysicalPath
	}
	if types.ParseProviderScheme(innerPath) != provider {
		return "", 0, ErrLegacyResourceBackendMismatch
	}
	if !s.matchesExactResourceBackend(resource.StorageBackendID, provider) {
		return "", 0, ErrLegacyResourceBackendMismatch
	}

	reader, err := s.inner.GetFile(ctx, resource.PhysicalPath)
	if err != nil {
		return "", 0, err
	}
	if reader == nil {
		return "", 0, fmt.Errorf("open legacy resource: nil reader")
	}
	digest := sha256.New()
	size, readErr := io.Copy(digest, &assetIntegrityReader{ctx: ctx, reader: reader})
	closeErr := reader.Close()
	if readErr != nil {
		return "", 0, readErr
	}
	if closeErr != nil {
		return "", 0, closeErr
	}
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	if resource.Size > 0 && size != resource.Size {
		return "", 0, ErrLegacyResourceSizeMismatch
	}
	return hex.EncodeToString(digest.Sum(nil)), size, nil
}

func (s *resourceCatalogFileService) matchesExactResourceBackend(
	storageBackendID, provider string,
) bool {
	if s == nil || s.inner == nil || provider == "" || provider == "dummy" {
		return false
	}
	if backend, ok := s.inner.(*backendScopedFileService); ok {
		if backend == nil || backend.inner == nil {
			return false
		}
		driverProvider, known := concreteFileServiceProvider(backend.inner)
		if driverProvider == "dummy" || (known && driverProvider != provider) {
			return false
		}
		if storageBackendID != "" {
			return backend.backendID == storageBackendID
		}
		// An empty storage_backend_id may only read through a backendScopedFileService
		// when that backend was explicitly verified as a legacy alias for provider.
		return s.legacyAliasBackendID != "" &&
			s.legacyAliasBackendID == backend.backendID &&
			s.legacyAliasProvider == provider
	}
	if storageBackendID != "" {
		// A backend-pinned resource must never fall back to an unscoped driver.
		return false
	}
	driverProvider, known := concreteFileServiceProvider(s.inner)
	if driverProvider == "dummy" || (known && driverProvider != provider) {
		return false
	}
	return true
}

func concreteFileServiceProvider(svc interfaces.FileService) (string, bool) {
	switch svc.(type) {
	case *DummyFileService:
		return "dummy", true
	case *localFileService:
		return "local", true
	case *minioFileService:
		return "minio", true
	case *cosFileService:
		return "cos", true
	case *tosFileService:
		return "tos", true
	case *s3FileService:
		return "s3", true
	case *obsFileService:
		return "obs", true
	case *ossFileService:
		return "oss", true
	case *ks3FileService:
		return "ks3", true
	default:
		return "", false
	}
}
