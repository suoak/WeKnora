package access

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
)

// DocumentMetadata loads the authorized metadata for one document.
func (g *PortalManifestGrant) DocumentMetadata(
	ctx context.Context,
	id string,
) (*types.PortalManifestDocumentMetadata, error) {
	page, err := g.readContent(
		ctx,
		types.PortalManifestContentQuery{Kind: types.PortalManifestContentMetadata, DocumentID: id},
	)
	if err != nil {
		return nil, err
	}
	return page.Document, nil
}

// ReadDocument reads a bounded document and rechecks access before returning it.
func (g *PortalManifestGrant) ReadDocument(
	ctx context.Context,
	id string,
) (*types.PortalManifestContentPageResult, error) {
	return g.readContent(
		ctx,
		types.PortalManifestContentQuery{Kind: types.PortalManifestContentAll, DocumentID: id, Limit: 1000},
	)
}

// ReadDocumentPage reads a page of canonical text chunks in document order.
func (g *PortalManifestGrant) ReadDocumentPage(
	ctx context.Context,
	id string,
	offset, limit int,
) (*types.PortalManifestContentPageResult, error) {
	return g.readContent(
		ctx,
		types.PortalManifestContentQuery{
			Kind:       types.PortalManifestContentPage,
			DocumentID: id,
			Offset:     offset,
			Limit:      limit,
		},
	)
}

// ReadDocumentMatches returns matching chunks and their immediate neighbors.
func (g *PortalManifestGrant) ReadDocumentMatches(
	ctx context.Context,
	id, query string,
	offset, limit int,
) (*types.PortalManifestContentPageResult, error) {
	return g.readContent(
		ctx,
		types.PortalManifestContentQuery{
			Kind:       types.PortalManifestContentMatches,
			DocumentID: id,
			Query:      query,
			Offset:     offset,
			Limit:      limit,
		},
	)
}

// ReadCanonicalChunk loads one chunk from its authorized document.
func (g *PortalManifestGrant) ReadCanonicalChunk(
	ctx context.Context,
	id, chunk string,
) (*types.PortalManifestContentPageResult, error) {
	return g.readContent(
		ctx,
		types.PortalManifestContentQuery{
			Kind:       types.PortalManifestContentChunk,
			DocumentID: id,
			ChunkID:    chunk,
			Limit:      1,
		},
	)
}

func (g *PortalManifestGrant) readContent(
	ctx context.Context,
	q types.PortalManifestContentQuery,
) (*types.PortalManifestContentPageResult, error) {
	if ctx == nil || !q.Valid() {
		return nil, ErrForbidden
	}
	ctx = WithoutPortalSnapshotReads(ctx)
	if err := g.freshIdentity(ctx); err != nil {
		return nil, err
	}
	store, ok := g.store.(types.PortalPublishedManifestContentStore)
	if !ok {
		return nil, ErrForbidden
	}
	page, err := store.ReadPortalManifestContent(ctx, g.request, q)
	if err != nil {
		return nil, err
	}
	if page == nil || !page.Manifest.ValidFor(g.request) || *page.Manifest != g.manifest || page.Document == nil ||
		page.Total < 0 {
		return nil, ErrForbidden
	}
	d := page.Document
	if d.ID != q.DocumentID || d.TenantID != g.request.TenantID || d.KnowledgeBaseID != g.request.KBID ||
		d.Type != "file" && d.Type != types.KnowledgeTypeManual ||
		d.ParseStatus != types.ParseStatusCompleted ||
		d.EnableStatus != "enabled" {
		return nil, ErrForbidden
	}
	expected := min(int64(q.Limit), max(int64(0), page.Total-int64(q.Offset)))
	if q.Kind == types.PortalManifestContentMetadata {
		if page.Total != 0 {
			return nil, ErrForbidden
		}
		expected = 0
	}
	if q.Kind == types.PortalManifestContentAll && page.Total > 1000 ||
		q.Kind == types.PortalManifestContentChunk && page.Total != 1 ||
		int64(len(page.Chunks)) != expected {
		return nil, ErrForbidden
	}
	out := &types.PortalManifestContentPageResult{Total: page.Total, Chunks: make([]*types.Chunk, 0, len(page.Chunks))}
	m := *page.Manifest
	out.Manifest = &m
	metadata := *d
	metadata.CustomMetadata = append(types.JSON{}, d.CustomMetadata...)
	out.Document = &metadata
	seen := map[string]bool{}
	for _, chunk := range page.Chunks {
		if chunk == nil || chunk.ID == "" || seen[chunk.ID] || chunk.KnowledgeID != q.DocumentID ||
			chunk.KnowledgeBaseID != g.request.KBID ||
			chunk.TenantID != g.request.TenantID ||
			chunk.DeletedAt.Valid ||
			!chunk.IsEnabled ||
			chunk.ChunkType != types.ChunkTypeText ||
			q.Kind == types.PortalManifestContentChunk && chunk.ID != q.ChunkID {
			return nil, ErrForbidden
		}
		seen[chunk.ID] = true
		clonedChunk := *chunk
		clonedChunk.SourceLocators = append(types.SourceLocators{}, chunk.SourceLocators...)
		for i := range clonedChunk.SourceLocators {
			clonedChunk.SourceLocators[i].BBox = append([]float64{}, chunk.SourceLocators[i].BBox...)
		}
		out.Chunks = append(out.Chunks, &clonedChunk)
	}
	if err := g.MatchesDocuments(ctx, []string{q.DocumentID}); err != nil {
		return nil, err
	}
	return out, nil
}
