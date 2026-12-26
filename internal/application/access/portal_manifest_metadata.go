package access

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/Tencent/WeKnora/internal/types"
)

// ListDocumentsPage returns an authorized page and total from one snapshot.
func (g *PortalManifestGrant) ListDocumentsPage(
	ctx context.Context,
	keyword string,
	page, size int,
) (*types.PortalManifestMetadataPage, error) {
	if page < 1 || page > 10000 || size < 1 || size > 100 {
		return nil, ErrForbidden
	}
	return g.readMetadata(
		ctx,
		types.PortalManifestMetadataQuery{
			Kind:    types.PortalManifestMetadataList,
			Keyword: keyword,
			Offset:  (page - 1) * size,
			Limit:   size,
		},
	)
}

// SearchDocuments ranks authorized title and filename matches.
// Limit may include the existing one-row lookahead used for truncated status.
func (g *PortalManifestGrant) SearchDocuments(
	ctx context.Context,
	keyword string,
	limit int,
) (*types.PortalManifestMetadataPage, error) {
	keyword = strings.TrimSpace(keyword)
	if err := ValidatePortalQuery(keyword); err != nil {
		return nil, err
	}
	return g.readMetadata(
		ctx,
		types.PortalManifestMetadataQuery{Kind: types.PortalManifestMetadataSearch, Keyword: keyword, Limit: limit},
	)
}

func (g *PortalManifestGrant) readMetadata(
	ctx context.Context,
	q types.PortalManifestMetadataQuery,
) (*types.PortalManifestMetadataPage, error) {
	if ctx == nil || !q.Valid() {
		return nil, ErrForbidden
	}
	ctx = WithoutPortalSnapshotReads(ctx)
	if err := g.freshIdentity(ctx); err != nil {
		return nil, err
	}
	store, ok := g.store.(types.PortalPublishedManifestMetadataStore)
	if !ok {
		return nil, ErrForbidden
	} // Never call the old adapter with nil IDs.
	page, err := store.ReadPortalManifestMetadata(ctx, g.request, q)
	if err != nil {
		return nil, err
	}
	if page == nil || !page.Manifest.ValidFor(g.request) || *page.Manifest != g.manifest || page.Total < 0 ||
		page.Total > g.manifest.ReadableDocCount {
		return nil, ErrForbidden
	}
	expected := min(int64(q.Limit), max(int64(0), page.Total-int64(q.Offset)))
	if int64(len(page.Documents)) != expected {
		return nil, ErrForbidden
	}
	out := &types.PortalManifestMetadataPage{
		Total:     page.Total,
		Documents: make([]types.PortalManifestDocumentMetadata, 0, len(page.Documents)),
	}
	facts := *page.Manifest
	out.Manifest = &facts
	ids := make([]string, 0, len(page.Documents))
	seen := map[string]bool{}
	for _, row := range page.Documents {
		if row.ID == "" || strings.TrimSpace(row.ID) != row.ID || seen[row.ID] || row.TenantID != g.request.TenantID ||
			row.KnowledgeBaseID != g.request.KBID ||
			row.Type != "file" && row.Type != types.KnowledgeTypeManual ||
			row.ParseStatus != types.ParseStatusCompleted ||
			row.EnableStatus != "enabled" ||
			row.UpdatedAt.IsZero() {
			return nil, ErrForbidden
		}
		seen[row.ID] = true
		ids = append(ids, row.ID)
		if row.Title, err = SanitizePortalText(row.Title); err != nil {
			return nil, err
		}
		if q.Kind == types.PortalManifestMetadataSearch {
			row.FileName, err = SanitizePortalText(row.FileName)
		} else {
			row.FileName, err = SanitizePortalOutputText(row.FileName)
		}
		if err != nil {
			return nil, err
		}
		keyword := strings.ToLower(q.Keyword)
		matches := keyword == "" || strings.Contains(strings.ToLower(row.Title), keyword)
		if q.Kind == types.PortalManifestMetadataSearch {
			matches = matches || strings.Contains(strings.ToLower(row.FileName), keyword)
		}
		if !matches {
			return nil, ErrForbidden
		}
		if row.FileType, err = SanitizePortalOutputText(row.FileType); err != nil {
			return nil, err
		}
		if len(row.CustomMetadata) > 0 {
			metadata, e := row.CustomMetadata.Map()
			if e != nil {
				return nil, ErrForbidden
			}
			encoded, e := json.Marshal(SanitizePortalCustomMetadata(metadata))
			if e != nil {
				return nil, e
			}
			row.CustomMetadata = types.JSON(encoded)
		}
		out.Documents = append(out.Documents, row)
	}
	// A separate new live transaction after all metadata work, even for an
	// empty page whose total could otherwise leak revoked information.
	if len(ids) > 0 {
		err = g.MatchesDocuments(ctx, ids)
	} else {
		err = g.Revalidate(ctx)
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}
