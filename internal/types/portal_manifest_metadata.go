package types

import (
	"context"
	"strings"
	"time"
)

// PortalManifestMetadataKind selects listing or ranked metadata search.
type PortalManifestMetadataKind string

// Metadata operations select the ordering and matching rules.
const (
	PortalManifestMetadataList   PortalManifestMetadataKind = "list"
	PortalManifestMetadataSearch PortalManifestMetadataKind = "search"
)

// PortalManifestMetadataQuery describes a bounded list or search request.
// This is a bounded metadata operation, not an empty document allow-set. List
// offsets retain the existing request-local semantics; concurrent insert/delete
// across requests can move positions. No keyset/ABA completeness is promised.
type PortalManifestMetadataQuery struct {
	Kind          PortalManifestMetadataKind
	Keyword       string
	Offset, Limit int
}

// Valid checks the input bounds and required fields for this operation.
func (q PortalManifestMetadataQuery) Valid() bool {
	if len(q.Keyword) > 4096 || q.Offset < 0 || q.Offset > 999900 || q.Limit < 1 {
		return false
	}
	switch q.Kind {
	case PortalManifestMetadataList:
		return q.Limit <= 100
	case PortalManifestMetadataSearch:
		return q.Offset == 0 && q.Limit <= 101 && strings.TrimSpace(q.Keyword) != "" &&
			strings.TrimSpace(q.Keyword) == q.Keyword
	default:
		return false
	}
}

// PortalManifestDocumentMetadata holds the projected fields used for document results.
// Explicit safe projection: there are no document bodies, file paths, source
// URLs, credentials, or arbitrary Knowledge fields in this capability result.
// CustomMetadata is descriptive metadata and still needs output sanitization.
type PortalManifestDocumentMetadata struct {
	ID                                                         string
	TenantID                                                   uint64
	KnowledgeBaseID                                            string
	Title, FileName, FileType, Type, ParseStatus, EnableStatus string
	CreatedAt, UpdatedAt                                       time.Time
	FileHash                                                   string
	CustomMetadata                                             JSON
}

// PortalManifestMetadataPage pairs projected documents with a total and a consistency fence.
type PortalManifestMetadataPage struct {
	Manifest  *PortalKBManifest
	Total     int64
	Documents []PortalManifestDocumentMetadata
}

// PortalPublishedManifestMetadataStore reads a metadata page and its fence in one snapshot.
// Optional, separate from the old ID-only metadata adapter. The manifest and
// count/page must come from one newly owned short read-only transaction. The
// caller rechecks the immutable grant and all selected IDs before returning.
type PortalPublishedManifestMetadataStore interface {
	ReadPortalManifestMetadata(
		context.Context,
		PortalManifestRequest,
		PortalManifestMetadataQuery,
	) (*PortalManifestMetadataPage, error)
}
