package types

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestKnowledgeEvidenceCanonicalBinding(t *testing.T) {
	ref := &SearchResult{
		KnowledgeID: "doc", KnowledgeBaseID: "kb", Content: "private source",
		Metadata: map[string]string{"tenant_id": "2", "web_source_updated_at": "0001-01-01T00:00:00Z"},
	}
	clean, err := CanonicalKnowledgeEvidence(References{ref, ref})
	require.NoError(t, err, "valid legacy zero timestamps retain exact version semantics")
	require.Len(t, clean, 1)
	require.Empty(t, clean[0].Content)
	ref.Metadata["web_source_updated_at"] = "malformed"
	_, err = CanonicalKnowledgeEvidence(References{ref})
	require.Error(t, err)
	require.Equal(t, "0001-01-01T00:00:00Z", clean[0].Metadata["web_source_updated_at"])
	require.False(t, KnowledgeEvidenceExtends(clean, References{}))
	other := &SearchResult{KnowledgeID: "doc", KnowledgeBaseID: "other", Metadata: clean[0].Metadata}
	_, err = CanonicalKnowledgeEvidence(References{clean[0], other})
	require.Error(t, err)
}
