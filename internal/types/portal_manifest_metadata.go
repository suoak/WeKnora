package types

import (
	"context"
	"strings"
	"time"
)

type PortalManifestMetadataKind string

const (
	PortalManifestMetadataList   PortalManifestMetadataKind = "list"
	PortalManifestMetadataSearch PortalManifestMetadataKind = "search"
)

// This is a bounded metadata operation, not an empty document allow-set. List
// offsets retain the existing request-local semantics; concurrent insert/delete
// across requests can move positions. No keyset/ABA completeness is promised.
type PortalManifestMetadataQuery struct {
	Kind          PortalManifestMetadataKind
	Keyword       string
	Offset, Limit int
}

func (q PortalManifestMetadataQuery) Valid() bool {
	if len(q.Keyword) > 4096 || q.Offset < 0 || q.Offset > 999900 || q.Limit < 1 {
		return false
	}
	switch q.Kind {
	case PortalManifestMetadataList:
		return q.Limit <= 100
	case PortalManifestMetadataSearch:
		return q.Offset == 0 && q.Limit <= 101 && strings.TrimSpace(q.Keyword) != "" && strings.TrimSpace(q.Keyword) == q.Keyword
	default:
		return false
	}
}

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

type PortalManifestMetadataPage struct {
	Manifest  *PortalKBManifest
	Total     int64
	Documents []PortalManifestDocumentMetadata
}

// Optional, separate from the old ID-only metadata adapter. The manifest and
// count/page must come from one newly owned short read-only transaction. The
// caller rechecks the immutable grant and all selected IDs before returning.
type PortalPublishedManifestMetadataStore interface {
	ReadPortalManifestMetadata(context.Context, PortalManifestRequest, PortalManifestMetadataQuery) (*PortalManifestMetadataPage, error)
}
