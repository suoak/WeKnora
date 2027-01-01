package types

import (
	"context"
	"strings"
)

// PortalManifestContentKind selects a bounded document or chunk read.
type PortalManifestContentKind string

// Content operations select the required canonical projection.
const (
	PortalManifestContentMetadata PortalManifestContentKind = "metadata"
	PortalManifestContentAll      PortalManifestContentKind = "all"
	PortalManifestContentPage     PortalManifestContentKind = "page"
	PortalManifestContentMatches  PortalManifestContentKind = "matches"
	PortalManifestContentChunk    PortalManifestContentKind = "chunk"
)

// PortalManifestContentQuery identifies the document and requested content window.
type PortalManifestContentQuery struct {
	Kind                       PortalManifestContentKind
	DocumentID, ChunkID, Query string
	Offset, Limit              int
}

// Valid checks the input bounds and required fields for this operation.
func (q PortalManifestContentQuery) Valid() bool {
	if q.DocumentID == "" || strings.TrimSpace(q.DocumentID) != q.DocumentID || q.Offset < 0 || len(q.Query) > 4096 {
		return false
	}
	switch q.Kind {
	case PortalManifestContentMetadata:
		return q.ChunkID == "" && q.Query == "" && q.Offset == 0 && q.Limit == 0
	case PortalManifestContentAll:
		return q.ChunkID == "" && q.Query == "" && q.Offset == 0 && q.Limit == 1000
	case PortalManifestContentChunk:
		return q.ChunkID != "" && strings.TrimSpace(q.ChunkID) == q.ChunkID && q.Query == "" && q.Offset == 0 &&
			q.Limit == 1
	case PortalManifestContentPage:
		return q.ChunkID == "" && q.Query == "" && q.Limit > 0 && q.Limit <= 100
	case PortalManifestContentMatches:
		return q.ChunkID == "" && q.Query != "" && q.Limit > 0 && q.Limit <= 100
	default:
		return false
	}
}

// PortalManifestContentPageResult contains canonical facts for the service to sanitize.
// Internal canonical facts, not an MCP response. The service must keep its
// existing canonical equality/sanitization/locator projection before output.
type PortalManifestContentPageResult struct {
	Manifest *PortalKBManifest
	Document *PortalManifestDocumentMetadata
	Chunks   []*Chunk
	Total    int64
}

// PortalPublishedManifestContentStore reads content and authorization facts in one snapshot.
type PortalPublishedManifestContentStore interface {
	ReadPortalManifestContent(
		context.Context,
		PortalManifestRequest,
		PortalManifestContentQuery,
	) (*PortalManifestContentPageResult, error)
}
