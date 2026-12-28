package file

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	secutils "github.com/Tencent/WeKnora/internal/utils"
)

// CheckBoundLocalMetadata never constructs a provider or opens source content.
// Wrappers without this reviewed binding contract, URLs and legacy unbound
// paths are unsupported. Presence deliberately does not assert readability.
func CheckBoundLocalMetadata(
	ctx context.Context,
	svc interfaces.FileService,
	path string,
	tenant uint64,
	knowledge string,
) string {
	if ctx.Err() != nil || tenant == 0 || knowledge == "" {
		return "unknown"
	}
	bound, ok := svc.(*backendScopedFileService)
	if !ok || bound == nil {
		return "unknown"
	}
	backend, inner, ok := types.ParseStorageBackendPath(path)
	if !ok || backend == "" || backend != bound.backendID {
		return "unknown"
	}
	local, ok := bound.inner.(*localFileService)
	if !ok || local == nil {
		return "unknown"
	}
	return checkLocalMetadata(ctx, local.baseDir, nil, inner, tenant, knowledge)
}

// CheckCurrentLocalMetadata accepts only a binding just read from the current
// tenant backend registry. Catalog decorators are transparent here: no catalog
// Resolve, registration, URL generation or provider method is called.
func CheckCurrentLocalMetadata(
	ctx context.Context,
	svc interfaces.FileService,
	path,
	currentBackend string,
	tenant uint64,
	knowledge string,
) string {
	backend, inner, ok := types.ParseStorageBackendPath(path)
	if !ok || backend == "" || backend != currentBackend || tenant == 0 || knowledge == "" || ctx.Err() != nil {
		return "unknown"
	}
	// Only the known, stateless decorator is traversed, never an arbitrary
	// FileService implementation. Bound decorators still have to match.
	for depth := 0; depth < 4; depth++ {
		switch wrapped := svc.(type) {
		case *resourceCatalogFileService:
			if wrapped == nil {
				return "unknown"
			}
			svc = wrapped.inner
		case *backendScopedFileService:
			if wrapped == nil || wrapped.backendID != currentBackend {
				return "unknown"
			}
			svc = wrapped.inner
		case *localFileService:
			if wrapped == nil {
				return "unknown"
			}
			return checkLocalMetadata(ctx, wrapped.baseDir, nil, inner, tenant, knowledge)
		default:
			return "unknown"
		}
	}
	return "unknown"
}

func checkLocalMetadata(
	ctx context.Context,
	base string,
	prefix []string,
	inner string,
	tenant uint64,
	knowledge string,
) string {
	return walkLocalMetadata(ctx, base, prefix, inner, tenant, knowledge, nil)
}

func closeReparseReadHandle(ctx context.Context, handle io.Closer) {
	if err := handle.Close(); err != nil {
		logger.Warn(ctx, "Failed to close reparse source handle")
	}
}

func walkLocalMetadata(
	ctx context.Context,
	base string,
	prefix []string,
	inner string,
	tenant uint64,
	knowledge string,
	visit func(*os.Root, string, os.FileInfo) error,
) string {
	if !strings.HasPrefix(inner, localScheme) {
		return "unknown"
	}
	rel := strings.TrimPrefix(inner, localScheme)
	parts := strings.Split(rel, "/")
	if len(parts) != 3 || parts[0] != strconv.FormatUint(tenant, 10) || parts[1] != knowledge ||
		strings.Contains(rel, "\\") || !filepath.IsLocal(rel) || parts[2] == "." || parts[2] == ".." ||
		parts[2] == "" {
		return "unknown"
	}
	parts = append(prefix, parts...)
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "unknown"
		}
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return "unknown"
	}
	defer closeReparseReadHandle(ctx, root)

	// Hold each directory root, and compare its opened identity to Lstat,
	// so a rename/symlink swap cannot select a different tenant directory.
	current := root
	for i, part := range parts {
		if ctx.Err() != nil {
			return "unknown"
		}
		info, err := current.Lstat(part)
		if err != nil {
			if i >= len(prefix) && ctx.Err() == nil && errors.Is(err, os.ErrNotExist) {
				return "missing"
			}
			return "unknown"
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "unknown"
		}
		if i == len(parts)-1 {
			if !info.Mode().IsRegular() {
				return "unknown"
			}
			if visit != nil {
				if err := visit(current, part, info); err != nil {
					return "unknown"
				}
			}
			break
		}
		if !info.IsDir() {
			return "unknown"
		}
		next, err := current.OpenRoot(part)
		if err != nil {
			return "unknown"
		}
		defer closeReparseReadHandle(ctx, next)
		actual, err := next.Stat(".")
		if err != nil || !os.SameFile(info, actual) {
			return "unknown"
		}
		current = next
	}

	if ctx.Err() != nil {
		return "unknown"
	}
	return "present"
}

// CheckCurrentLocalBackendMetadata uses the same trusted process base and
// validated backend prefix as the local factory. It never uses the global
// driver's possibly different root, nor initializes a remote provider.
func CheckCurrentLocalBackendMetadata(
	ctx context.Context,
	backend *types.StorageBackend,
	path string,
	tenant uint64,
	knowledge string,
) string {
	return walkCurrentLocalBackend(ctx, backend, path, tenant, knowledge, nil)
}

func walkCurrentLocalBackend(
	ctx context.Context,
	backend *types.StorageBackend,
	path string,
	tenant uint64,
	knowledge string,
	visit func(*os.Root, string, os.FileInfo) error,
) string {
	if backend == nil || backend.TenantID != tenant || backend.Provider != "local" ||
		backend.Status != types.StorageBackendStatusActive || backend.DeletedAt.Valid {
		return "unknown"
	}
	base := strings.TrimSpace(os.Getenv("LOCAL_STORAGE_BASE_DIR"))
	if base == "" {
		base = "/data/files"
	}
	id, inner, ok := types.ParseStorageBackendPath(path)
	if !ok || id == "" || id != backend.ID || tenant == 0 || knowledge == "" || ctx.Err() != nil {
		return "unknown"
	}
	prefix := strings.TrimSpace(backend.Config.PathPrefix)
	if _, err := secutils.SafeJoinUnderBase(base, prefix); err != nil {
		return "unknown"
	}
	// Walk even the backend prefix below the trusted base via held roots.
	// A missing prefix means the backend itself could not be verified.
	var dirs []string
	if prefix != "" {
		if !filepath.IsLocal(prefix) || strings.ContainsAny(prefix, `\:`) {
			return "unknown"
		}
		dirs = strings.Split(strings.TrimSuffix(prefix, "/"), "/")
	}
	return walkLocalMetadata(ctx, base, dirs, inner, tenant, knowledge, visit)
}

// WithCurrentLocalBackendFile is used only by an authorized reparse, not GET.
// The held directory and final file identity are shared with the stat walker;
// no path escapes and the file is closed before releasing any directory root.
func WithCurrentLocalBackendFile(
	ctx context.Context,
	backend *types.StorageBackend,
	path string,
	tenant uint64,
	knowledge string,
	use func(*os.File, os.FileInfo) error,
) error {
	if use == nil {
		return types.ErrReparseCleanupReview
	}
	var failure error
	status := walkCurrentLocalBackend(ctx, backend, path, tenant, knowledge, func(parent *os.Root, name string,
		observed os.FileInfo,
	) error {
		file, err := parent.Open(name)
		if err != nil {
			failure = err
			return err
		}
		defer closeReparseReadHandle(ctx, file)
		opened, err := file.Stat()
		if err != nil {
			failure = err
			return err
		}
		if !os.SameFile(observed, opened) {
			failure = types.ErrReparseCleanupReview
			return failure
		}
		failure = use(file, opened)
		if failure == nil {
			current, err := parent.Lstat(name)
			if err != nil || !os.SameFile(opened, current) {
				failure = types.ErrReparseCleanupReview
			}
		}
		return failure
	})
	if failure != nil {
		return failure
	}
	if status != "present" {
		return types.ErrReparseCleanupReview
	}
	return nil
}
