package service

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/application/service/retriever"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestWebAuthorizationBranchesKeepOriginalRankingUnit(t *testing.T) {
	for _, mode := range []string{"vector", "keyword", "hybrid"} {
		t.Run(mode, func(t *testing.T) {
			models := newWebEmbeddingRecordingModelService()
			models.addModel("m", "https://embed.example/v1", "synthetic", "bge-m3", []float32{1, 2, 3})
			kbs := map[string]*types.KnowledgeBase{
				"a": newVectorOnlyScopeKB("a", 1, "m"),
				"b": newVectorOnlyScopeKB("b", 1, "m"),
			}
			kbs["b"].VectorStoreID = kbs["a"].VectorStoreID
			for _, kb := range kbs {
				kb.IndexingStrategy.KeywordEnabled = true
			}
			f := newWebScopeTestFixture(t, models, kbs, "a", "b")
			ctx := types.WithExecutionTenant(f.ctx, 1)
			for _, engine := range f.engines {
				engine.enforceDocumentGuard = true
				engine.resultFor = func(p types.RetrieveParams) []*types.IndexWithScore {
					require.Len(t, p.KnowledgeBaseIDs, 1)
					if p.KnowledgeBaseIDs[0] == "b" {
						weak := 0.1
						if p.RetrieverType == types.KeywordsRetrieverType {
							weak = 5
						}
						return []*types.IndexWithScore{{ChunkID: "000-weak", KnowledgeBaseID: "b", Score: weak}}
					}
					first, second := 0.95, 0.9
					if p.RetrieverType == types.KeywordsRetrieverType {
						first, second = 10, 9
					}
					return []*types.IndexWithScore{
						{ChunkID: "strong-1", KnowledgeBaseID: "a", Score: first},
						{ChunkID: "strong-2", KnowledgeBaseID: "a", Score: second},
					}
				}
			}
			params := types.SearchParams{
				QueryText: "q", DisableVectorMatch: mode == "keyword", DisableKeywordsMatch: mode == "vector",
			}
			groups, err := f.svc.resolveStoreGroups(
				ctx, kbs["a"], []*types.KnowledgeBase{kbs["a"], kbs["b"]}, params, 2,
			)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			// Reproduce the old per-KB source lists before the recombination.
			before, err := groups[0].Engine.Retrieve(ctx, paramsWithTopK(groups[0]))
			require.NoError(t, err)
			vectors, keywords := classifyRetrievalResults(ctx, before)
			old := fuseOrDeduplicate(ctx, vectors, keywords, nil)
			require.Len(t, old, 3)
			if mode != "vector" {
				require.NotEqual(t, []string{"strong-1", "strong-2"}, []string{old[0].ChunkID, old[1].ChunkID})
			}
			after, err := f.svc.retrieveFromStores(ctx, groups, retriever.EngineAwareNormalizer{})
			require.NoError(t, err)
			for _, r := range after {
				require.Len(t, r.Results, 2)
				require.Equal(t, "strong-1", r.Results[0].ChunkID)
				require.Equal(t, "strong-2", r.Results[1].ChunkID)
			}
			vectors, keywords = classifyRetrievalResults(ctx, after)
			hits := fuseOrDeduplicate(ctx, vectors, keywords, nil)
			require.Len(t, hits, 2)
			require.Equal(t, []string{"strong-1", "strong-2"}, []string{hits[0].ChunkID, hits[1].ChunkID})
			for _, engine := range f.engines {
				for _, r := range engine.records {
					require.Len(t, r.params.KnowledgeBaseIDs, 1)
					f.assertIdentityPreserved(r.ctx, t, "ranked branch")
				}
			}
		})
	}
}

func TestWebRankingKeepsSeparateStoreAndIndexUnits(t *testing.T) {
	for _, separateStore := range []bool{false, true} {
		label := map[bool]string{false: "document versus FAQ index", true: "separate stores"}[separateStore]
		t.Run(label, func(t *testing.T) {
			models := newWebEmbeddingRecordingModelService()
			models.addModel("m", "https://embed.example/v1", "synthetic", "bge-m3", []float32{1, 2, 3})
			kbs := map[string]*types.KnowledgeBase{
				"a": newVectorOnlyScopeKB("a", 1, "m"),
				"b": newVectorOnlyScopeKB("b", 1, "m"),
			}
			if !separateStore {
				kbs["b"].VectorStoreID = kbs["a"].VectorStoreID
				kbs["b"].Type = types.KnowledgeBaseTypeFAQ
			}
			f := newWebScopeTestFixture(t, models, kbs, "a", "b")
			ctx := types.WithExecutionTenant(f.ctx, 1)
			for _, engine := range f.engines {
				engine.enforceDocumentGuard = true
				engine.resultFor = func(p types.RetrieveParams) []*types.IndexWithScore {
					id := p.KnowledgeBaseIDs[0]
					score := 0.9
					if id == "b" {
						score = 0.1
					}
					return []*types.IndexWithScore{{ChunkID: id, KnowledgeBaseID: id, Score: score}}
				}
			}
			groups, err := f.svc.resolveStoreGroups(
				ctx, kbs["a"], []*types.KnowledgeBase{kbs["a"], kbs["b"]},
				types.SearchParams{QueryText: "q", DisableKeywordsMatch: true}, 2,
			)
			require.NoError(t, err)
			results, err := f.svc.retrieveFromStores(ctx, groups, retriever.EngineAwareNormalizer{})
			require.NoError(t, err)
			require.Len(t, results, 2, "distinct original units must not be merged or normalized together")
			scores := map[string]float64{}
			for _, result := range results {
				require.Len(t, result.Results, 1)
				scores[result.Results[0].ChunkID] = result.Results[0].Score
			}
			require.Equal(t, map[string]float64{"a": 0.9, "b": 0.1}, scores)
		})
	}
}

func TestWebRankingPreservesOriginalTopKRowBudget(t *testing.T) {
	models := newWebEmbeddingRecordingModelService()
	models.addModel("m", "https://embed.example/v1", "synthetic", "bge-m3", []float32{1, 2, 3})
	kbs := map[string]*types.KnowledgeBase{
		"a": newVectorOnlyScopeKB("a", 1, "m"),
		"b": newVectorOnlyScopeKB("b", 1, "m"),
	}
	kbs["b"].VectorStoreID = kbs["a"].VectorStoreID
	f := newWebScopeTestFixture(t, models, kbs, "a", "b")
	ctx := types.WithExecutionTenant(f.ctx, 1)
	for _, engine := range f.engines {
		engine.enforceDocumentGuard = true
		engine.resultFor = func(p types.RetrieveParams) []*types.IndexWithScore {
			if p.KnowledgeBaseIDs[0] == "b" {
				return []*types.IndexWithScore{{ChunkID: "weak", KnowledgeBaseID: "b", Score: 0.1}}
			}
			return []*types.IndexWithScore{
				{ChunkID: "same-winner", KnowledgeBaseID: "a", Score: 0.95},
				{ChunkID: "same-winner", KnowledgeBaseID: "a", Score: 0.9},
			}
		}
	}
	groups, err := f.svc.resolveStoreGroups(ctx, kbs["a"], []*types.KnowledgeBase{kbs["a"], kbs["b"]},
		types.SearchParams{QueryText: "q", DisableKeywordsMatch: true}, 2)
	require.NoError(t, err)
	results, err := f.svc.retrieveFromStores(ctx, groups, retriever.EngineAwareNormalizer{})
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Len(t, results[0].Results, 2)
	require.Equal(t, "same-winner", results[0].Results[0].ChunkID)
	require.Equal(t, "same-winner", results[0].Results[1].ChunkID)
	vectors, keywords := classifyRetrievalResults(ctx, results)
	fused := fuseOrDeduplicate(ctx, vectors, keywords, nil)
	require.Len(t, fused, 1,
		"deduplication must not pull an extra row into the original TopK budget")
	require.Equal(t, "same-winner", fused[0].ChunkID)
}
