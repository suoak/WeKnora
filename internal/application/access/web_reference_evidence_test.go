package access

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestWebReferenceMetadataCannotContradictFullEvidence(t *testing.T) {
	proof := types.References{{
		KnowledgeID: "doc", KnowledgeBaseID: "kb",
		Metadata: map[string]string{"tenant_id": "2", "web_source_updated_at": "2026-12-15T01:00:00Z"},
	}}
	ref := &types.SearchResult{KnowledgeID: "doc", KnowledgeBaseID: "kb"}
	require.NoError(t, checkCitedReferencesInEvidence(types.References{ref}, proof),
		"display metadata is optional; its authority comes from the separately validated full closure")
	require.ErrorIs(t, checkCitedReferencesInEvidence(types.References{ref}, nil), ErrForbidden)
	ref.Metadata = map[string]string{"tenant_id": "4"}
	require.ErrorIs(t, checkCitedReferencesInEvidence(types.References{ref}, proof), ErrForbidden)
	ref.Metadata = map[string]string{"web_source_updated_at": "2026-12-14T01:00:00Z"}
	require.ErrorIs(t, checkCitedReferencesInEvidence(types.References{ref}, proof), ErrForbidden)
	ref.Metadata = map[string]string{"tenant_id": "2", "web_source_updated_at": "2026-12-15T01:00:00Z"}
	require.NoError(t, checkCitedReferencesInEvidence(types.References{ref}, proof))
	ref.CitationSources = types.References{{
		KnowledgeID: "doc", KnowledgeBaseID: "kb",
		Metadata: map[string]string{"tenant_id": "4"},
	}}
	require.ErrorIs(t, checkCitedReferencesInEvidence(types.References{ref}, proof), ErrForbidden)
}
