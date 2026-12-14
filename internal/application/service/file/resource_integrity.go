package file

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strings"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/types"
)

type knowledgeResourceBindingLookup interface {
	CheckKnowledgeResourceBinding(context.Context, uint64, string, string, string) (bool, error)
}

// VerifyAssetResource hashes an exact bound resource for an authorized lifecycle
// operation. It returns no bytes or URL and does not grant read/download access.
// The caller resolves this service using the resource's original backend ID;
// unbound legacy resources require protected enrollment first, never fallback.
func (s *resourceCatalogFileService) VerifyAssetResource(
	ctx context.Context, grant *access.ResourceGrant, op types.ResourceOperation,
	ref access.ResourceRef, reference string, expected *recycle.ResourceReceipt,
) (recycle.ResourceReceipt, error) {
	var empty recycle.ResourceReceipt
	if op != types.ResourceTrash && op != types.ResourceRestore && op != types.ResourceArchive {
		return empty, access.ErrForbidden
	}
	if op == types.ResourceRestore && expected == nil {
		return empty, recycle.ErrIncomplete
	}
	if err := grant.RequireResource(ctx, op, ref); err != nil {
		return empty, err
	}
	if _, ok := types.ParseResourcePath(reference); !ok {
		return empty, recycle.ErrIncomplete
	}
	lookup, ok := s.catalog.(knowledgeResourceBindingLookup)
	if !ok {
		return empty, access.ErrForbidden
	}
	resource, err := s.catalog.Resolve(ctx, reference)
	if err != nil {
		return empty, err
	}
	if resource == nil || resource.ID == "" || types.BuildResourcePath(resource.Handle) != reference ||
		resource.TenantID != ref.TenantID || resource.State != types.ResourceStateActive ||
		resource.DeletedAt.Valid || resource.Lifecycle != types.ResourceLifecyclePersistent ||
		resource.ExpiresAt != nil || resource.Size < 0 {
		return empty, recycle.ErrIncomplete
	}
	before := *resource
	bound, err := lookup.CheckKnowledgeResourceBinding(ctx, ref.TenantID, ref.KBID, ref.KnowledgeID, resource.ID)
	if err != nil {
		return empty, err
	}
	if !bound {
		return empty, access.ErrForbidden
	}
	backend, ok := s.inner.(*backendScopedFileService)
	backendID, innerPath, scoped := types.ParseStorageBackendPath(resource.PhysicalPath)
	if !scoped {
		// Protected legacy enrollment pins the original backend in the catalog
		// without rewriting old physical URLs. No default backend is consulted.
		innerPath = resource.PhysicalPath
	}
	if !ok || backend == nil || backend.inner == nil || resource.StorageBackendID == "" ||
		backend.backendID != resource.StorageBackendID || (scoped && backendID != resource.StorageBackendID) ||
		types.ParseProviderScheme(innerPath) != resource.Provider || resource.Provider == "dummy" {
		return empty, recycle.ErrIncomplete
	}
	// Hashing may continue internally while a document is restoring. Normal
	// catalog reads stay closed; the opaque restore grant authorizes only this
	// integrity check, and is revalidated after the storage read.
	reader, err := backend.GetFile(ctx, resource.PhysicalPath)
	if err != nil {
		return empty, err
	}
	hash := sha256.New()
	size, readErr := io.Copy(hash, &assetIntegrityReader{ctx: ctx, reader: reader})
	closeErr := reader.Close()
	if readErr != nil {
		return empty, readErr
	}
	if closeErr != nil {
		return empty, closeErr
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	if (resource.Size > 0 && resource.Size != size) ||
		(resource.ContentHash != "" && !strings.EqualFold(resource.ContentHash, digest)) {
		return empty, recycle.ErrIncomplete
	}
	if expected != nil && (expected.ID != before.ID || expected.Size != size ||
		!strings.EqualFold(expected.SHA256, digest)) {
		return empty, recycle.ErrIncomplete
	}
	fresh, err := s.catalog.Resolve(ctx, reference)
	if err != nil {
		return empty, err
	}
	if fresh == nil || !sameAssetStorage(&before, fresh) {
		return empty, recycle.ErrIncomplete
	}
	bound, err = lookup.CheckKnowledgeResourceBinding(ctx, ref.TenantID, ref.KBID, ref.KnowledgeID, before.ID)
	if err != nil {
		return empty, err
	}
	if !bound {
		return empty, access.ErrForbidden
	}
	if err := grant.RequireResource(ctx, op, ref); err != nil {
		return empty, err
	}
	return recycle.ResourceReceipt{ID: before.ID, SHA256: digest, Size: size}, nil
}

type assetIntegrityReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r *assetIntegrityReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(b)
}

func sameAssetStorage(a, b *types.StoredResource) bool {
	return a.ID == b.ID && a.Handle == b.Handle && a.TenantID == b.TenantID &&
		a.StorageBackendID == b.StorageBackendID && a.Provider == b.Provider && a.PhysicalPath == b.PhysicalPath &&
		a.LocationHash == b.LocationHash && a.ContentHash == b.ContentHash && a.Size == b.Size &&
		b.State == types.ResourceStateActive && !b.DeletedAt.Valid &&
		b.Lifecycle == types.ResourceLifecyclePersistent && b.ExpiresAt == nil
}
