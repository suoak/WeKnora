package types

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPresentationContentTimeJSONIsOptionalAndCanonicalKnowledgeShapeUnchanged(t *testing.T) {
	at := time.Date(2026, 12, 4, 18, 5, 31, 0, time.UTC)
	knowledge := &Knowledge{ID: "doc", KnowledgeBaseID: "kb", Title: "Known"}
	raw, err := json.Marshal(knowledge)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "content_updated_at")

	dto := &KnowledgeSearchResult{
		Knowledge: knowledge, ContentUpdatedAt: &at, ContentUpdatedAtSource: ContentUpdatedAtSourceDocumentAdded,
	}
	raw, err = json.Marshal(dto)
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, "doc", decoded["id"])
	require.Equal(t, "2026-12-04T18:05:31Z", decoded["content_updated_at"])
	require.Equal(t, "document_added", decoded["content_updated_at_source"])

	withoutClock, err := json.Marshal(&KnowledgeSearchResult{Knowledge: knowledge})
	require.NoError(t, err)
	decoded = nil
	require.NoError(t, json.Unmarshal(withoutClock, &decoded))
	_, hasTime := decoded["content_updated_at"]
	_, hasSource := decoded["content_updated_at_source"]
	require.False(t, hasTime)
	require.False(t, hasSource)

	semantic := &SearchResult{ID: "chunk", KnowledgeID: "doc", KnowledgeBaseID: "kb"}
	raw, err = json.Marshal(semantic)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "content_updated_at")
	semantic.ContentUpdatedAt = &at
	semantic.ContentUpdatedAtSource = ContentUpdatedAtSourceContentChange
	raw, err = json.Marshal(semantic)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"content_updated_at":"2026-12-04T18:05:31Z"`)
	require.Contains(t, string(raw), `"content_updated_at_source":"content_change"`)
}

func TestContentTimeMetadataOnlyContextDetection(t *testing.T) {
	base := context.Background()
	require.False(t, IsContentTimeMetadataOnlyContext(base))
	require.True(t, IsContentTimeMetadataOnlyContext(WithLegacyKBAdminMetadata(base, "kb")))
	require.True(t, IsContentTimeMetadataOnlyContext(WithKnowledgeBaseCatalog(base, 1)))
	require.True(t, IsContentTimeMetadataOnlyContext(WithKBDeletionMetadata(base, "kb")))
	require.True(t, IsContentTimeMetadataOnlyContext(WithKnowledgeDeletionMetadata(base, "doc")))
	require.True(t, IsContentTimeMetadataOnlyContext(WithKnowledgeProcessingMetadata(base, "doc")))
}
