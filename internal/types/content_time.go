package types

import (
	"context"
	"time"
)

const (
	// ContentUpdatedAtSourceContentChange marks an observed content event.
	ContentUpdatedAtSourceContentChange = "content_change"
	// ContentUpdatedAtSourceDocumentAdded marks the explicit historical
	// fallback to a live document's own addition time.
	ContentUpdatedAtSourceDocumentAdded = "document_added"
)

// DocumentContentClockKey binds a content-clock lookup to the authorized
// document owner tuple. It is a lookup key, never authority by itself.
type DocumentContentClockKey struct {
	KnowledgeID     string
	KnowledgeBaseID string
	TenantID        uint64
}

// DocumentContentClock is the presentation metadata for one authorized
// document. ContentUpdatedAt is nil when no defensible clock is available.
type DocumentContentClock struct {
	ContentUpdatedAt       *time.Time
	ContentUpdatedAtSource string
}

// KnowledgeSearchResult is a presentation-only filename search row. It embeds
// the canonical Knowledge row unchanged and adds only optional clock metadata.
type KnowledgeSearchResult struct {
	*Knowledge
	ContentUpdatedAt       *time.Time `json:"content_updated_at,omitempty"`
	ContentUpdatedAtSource string     `json:"content_updated_at_source,omitempty"`
}

// IsContentTimeMetadataOnlyContext identifies server-established contexts that
// convey metadata/catalog access without content-read authority. Content clocks
// must never be projected or disclosed in these contexts.
func IsContentTimeMetadataOnlyContext(ctx context.Context) bool {
	if ctx == nil {
		return true
	}
	if value, ok := ctx.Value(legacyKBAdminMetadataKey{}).(string); ok && value != "" {
		return true
	}
	if KnowledgeBaseCatalogTenant(ctx) != 0 {
		return true
	}
	metadataKeys := []any{
		kbDeletionMetadataKey{}, knowledgeDeletionMetadataKey{}, knowledgeProcessingMetadataKey{},
	}
	for _, key := range metadataKeys {
		if value, ok := ctx.Value(key).(string); ok && value != "" {
			return true
		}
	}
	return false
}
