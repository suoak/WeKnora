package service

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestWebGroupedRetrievalUsesSingleKBGuardForEveryBranch(t *testing.T) {
	for _, sharedStore := range []bool{false, true} {
		t.Run(map[bool]string{false: "multiple stores", true: "single store"}[sharedStore], func(t *testing.T) {
			models := newWebEmbeddingRecordingModelService()
			models.addModel("m", "https://embed.example/v1", "secret", "bge-m3", []float32{1, 2, 3})
			kbs := map[string]*types.KnowledgeBase{
				"a": newVectorOnlyScopeKB("a", 1, "m"),
				"b": newVectorOnlyScopeKB("b", 1, "m"),
			}
			if sharedStore {
				kbs["b"].VectorStoreID = kbs["a"].VectorStoreID
			}
			f := newWebScopeTestFixture(t, models, kbs, "a", "b")
			for _, engine := range f.engines {
				engine.enforceDocumentGuard = true
			}
			_, err := access.GuardDocumentRetrieval(
				types.WithExecutionTenant(f.ctx, 1), types.PostgresRetrieverEngineType,
				types.RetrieveParams{KnowledgeBaseIDs: []string{"a", "b"}, TopK: 20})
			require.ErrorIs(t, err, access.ErrDocumentFilterDenied, "reproduce old grouped driver input")
			_, err = f.svc.HybridSearch(f.ctx, "a", types.SearchParams{
				QueryText: "q", KnowledgeBaseIDs: []string{"a", "b"}, DisableKeywordsMatch: true,
			})
			require.NoError(t, err)
			seen := map[string]int{}
			for _, engine := range f.engines {
				for _, record := range engine.recordsFor(types.VectorRetrieverType) {
					require.Len(t, record.params.KnowledgeBaseIDs, 1)
					seen[record.params.KnowledgeBaseIDs[0]]++
					f.assertIdentityPreserved(record.ctx, t, "retrieval")
				}
			}
			require.Equal(t, map[string]int{"a": 1, "b": 1}, seen)
			require.Equal(t, 1, models.embedCount())
			// The same already-issued scope must reject a deactivated caller;
			// splitting store params must never mint fresh authorization.
			before := f.totalRetrieveCalls()
			f.user.IsActive = false
			_, err = f.svc.HybridSearch(f.ctx, "a", types.SearchParams{
				QueryText: "q", KnowledgeBaseIDs: []string{"a", "b"}, DisableKeywordsMatch: true,
			})
			require.Error(t, err)
			require.Equal(t, before, f.totalRetrieveCalls())
			require.Equal(t, 1, models.embedCount())
		})
	}
}
