package service

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestWebSearchRevalidatesRevocationAfterEmptyBranch(t *testing.T) {
	models := newWebEmbeddingRecordingModelService()
	models.addModel("m-a", "https://embed.example/v1", "test-secret", "bge-m3", []float32{1, 2, 3})
	kbs := map[string]*types.KnowledgeBase{
		"a": newVectorOnlyScopeKB("a", 1, "m-a"),
		"b": newWikiScopeKB("b", 2),
	}
	policy := webQAPolicy{"b": {Mode: access.WebDocumentsNone}}
	fixture := newWebScopeTestFixtureWithPolicy(t, models, kbs, policy, nil, "a", "b")
	fixture.engines["a"].afterMutation = func() { fixture.user.IsActive = false }
	rows, err := fixture.svc.HybridSearch(fixture.ctx, "a", types.SearchParams{
		QueryText: "q", KnowledgeBaseIDs: []string{"a", "b"}, DisableKeywordsMatch: true,
	})
	require.Error(t, err)
	require.Empty(t, rows)
	require.EqualValues(t, 1, fixture.engines["a"].retrieveCalls.Load())
	require.Zero(t, fixture.engines["b"].retrieveCalls.Load())
}
