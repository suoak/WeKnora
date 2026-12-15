package service

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func webScopeDocument(id string, tenant uint64, kbID string) *types.Knowledge {
	return &types.Knowledge{ID: id, TenantID: tenant, KnowledgeBaseID: kbID}
}

func TestWebSearchDocumentScopeSplitsExplicitDocumentsByAuthoritativeKB(t *testing.T) {
	models := newWebEmbeddingRecordingModelService()
	models.addModel("m-a", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{1, 2, 3})
	models.addModel("m-b", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{1, 2, 3})
	kbs := map[string]*types.KnowledgeBase{
		"a": newVectorOnlyScopeKB("a", 1, "m-a"),
		"b": newVectorOnlyScopeKB("b", 2, "m-b"),
	}
	documents := map[string]*types.Knowledge{
		"doc-a": webScopeDocument("doc-a", 1, "a"),
		"doc-b": webScopeDocument("doc-b", 2, "b"),
	}
	fixture := newWebScopeTestFixtureWithPolicy(t, models, kbs, webQAPolicy{}, documents, "a", "b")

	results, err := fixture.svc.HybridSearch(fixture.ctx, "a", types.SearchParams{
		QueryText: "q", KnowledgeBaseIDs: []string{"a", "b"},
		KnowledgeIDs: []string{"doc-a", "doc-b"}, DisableKeywordsMatch: true,
	})
	require.NoError(t, err)
	require.Empty(t, results)

	aRecords := fixture.engines["a"].recordsFor(types.VectorRetrieverType)
	bRecords := fixture.engines["b"].recordsFor(types.VectorRetrieverType)
	require.Len(t, aRecords, 1)
	require.Len(t, bRecords, 1)
	assert.Equal(t, []string{"doc-a"}, aRecords[0].params.KnowledgeIDs,
		"KB A must search only its own explicit document")
	assert.Equal(t, []string{"doc-b"}, bRecords[0].params.KnowledgeIDs,
		"KB B must search only its own explicit document")
	assert.Equal(t, []string{"a"}, aRecords[0].params.KnowledgeBaseIDs)
	assert.Equal(t, []string{"b"}, bRecords[0].params.KnowledgeBaseIDs)
	assert.Equal(t, 1, models.embedCount(), "compatible branches share one query vector")
	assert.Equal(t, int64(2), fixture.totalRetrieveCalls())
}

func TestWebSearchDocumentScopeExplicitDocumentsOnlyForSecondarySkipPrimary(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy webQAPolicy
	}{
		{name: "primary inherited", policy: webQAPolicy{}},
		{name: "primary has selected ACL", policy: webQAPolicy{
			"a": {Mode: access.WebDocumentsSelected, IDs: []string{"doc-a"}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			models := newWebEmbeddingRecordingModelService()
			models.addModel("m-a", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{1, 1, 1})
			models.addModel("m-b", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{2, 2, 2})
			kbs := map[string]*types.KnowledgeBase{
				"a": newVectorOnlyScopeKB("a", 1, "m-a"),
				"b": newVectorOnlyScopeKB("b", 2, "m-b"),
			}
			documents := map[string]*types.Knowledge{
				"doc-a": webScopeDocument("doc-a", 1, "a"),
				"doc-b": webScopeDocument("doc-b", 2, "b"),
			}
			fixture := newWebScopeTestFixtureWithPolicy(t, models, kbs, tc.policy, documents, "a", "b")

			results, err := fixture.svc.HybridSearch(fixture.ctx, "a", types.SearchParams{
				QueryText: "q", KnowledgeBaseIDs: []string{"a", "b"},
				KnowledgeIDs: []string{"doc-b"}, DisableKeywordsMatch: true,
			})
			require.NoError(t, err)
			require.Empty(t, results)

			assert.Zero(t, fixture.engines["a"].retrieveCalls.Load(),
				"a KB with no explicit document for it must not be searched")
			assert.Empty(t, fixture.engines["a"].recordsFor(types.VectorRetrieverType))
			lookups := models.modelLookupsSnapshot()
			require.Len(t, lookups, 1)
			assert.Equal(t, "m-b", lookups[0].modelID,
				"an inactive primary must not trigger its model metadata lookup")
			assert.Equal(t, 1, models.embedCount(),
				"only the active secondary branch computes a vector")
			embeds := models.embedsSnapshot()
			require.Len(t, embeds, 1)
			assert.Equal(t, "m-b", embeds[0].modelID)
			bRecords := fixture.engines["b"].recordsFor(types.VectorRetrieverType)
			require.Len(t, bRecords, 1)
			assert.Equal(t, []string{"doc-b"}, bRecords[0].params.KnowledgeIDs)
			assert.Equal(t, uint64(2), types.MustTenantIDFromContext(bRecords[0].ctx))
		})
	}
}

func TestWebSearchDocumentScopeForgedDocumentFailsBeforeAnyModelCall(t *testing.T) {
	cases := []struct {
		name      string
		documents map[string]*types.Knowledge
		requested []string
	}{
		{
			name: "unknown document",
			documents: map[string]*types.Knowledge{
				"doc-a": webScopeDocument("doc-a", 1, "a"),
				"doc-b": webScopeDocument("doc-b", 2, "b"),
			},
			requested: []string{"doc-a", "forged-d"},
		},
		{
			name: "document from unauthorized KB not in requested targets",
			documents: map[string]*types.Knowledge{
				"doc-a":    webScopeDocument("doc-a", 1, "a"),
				"doc-b":    webScopeDocument("doc-b", 2, "b"),
				"d-secret": webScopeDocument("d-secret", 4, "d"),
			},
			requested: []string{"doc-a", "d-secret"},
		},
		{
			name: "document tenant does not match its KB owner",
			documents: map[string]*types.Knowledge{
				"doc-a":       webScopeDocument("doc-a", 1, "a"),
				"doc-b":       webScopeDocument("doc-b", 2, "b"),
				"wrong-owner": webScopeDocument("wrong-owner", 99, "b"),
			},
			requested: []string{"wrong-owner"},
		},
		{
			name: "document outside selected ACL",
			documents: map[string]*types.Knowledge{
				"doc-a":        webScopeDocument("doc-a", 1, "a"),
				"doc-a-denied": webScopeDocument("doc-a-denied", 1, "a"),
				"doc-b":        webScopeDocument("doc-b", 2, "b"),
			},
			requested: []string{"doc-a-denied"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			models := newWebEmbeddingRecordingModelService()
			models.addModel("m-a", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{1, 1, 1})
			models.addModel("m-b", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{1, 1, 1})
			models.addModel("m-d", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{1, 1, 1})
			kbs := map[string]*types.KnowledgeBase{
				"a": newVectorOnlyScopeKB("a", 1, "m-a"),
				"b": newVectorOnlyScopeKB("b", 2, "m-b"),
				"d": newVectorOnlyScopeKB("d", 4, "m-d"),
			}
			policy := webQAPolicy{}
			if tc.name == "document outside selected ACL" {
				policy["a"] = access.WebDocumentSelection{
					Mode: access.WebDocumentsSelected, IDs: []string{"doc-a"},
				}
			}
			fixture := newWebScopeTestFixtureWithPolicy(t, models, kbs, policy, tc.documents, "a", "b")

			results, err := fixture.svc.HybridSearch(fixture.ctx, "a", types.SearchParams{
				QueryText: "q", KnowledgeBaseIDs: []string{"a", "b"},
				KnowledgeIDs: tc.requested, DisableKeywordsMatch: true,
			})
			require.ErrorIs(t, err, access.ErrForbidden)
			require.Nil(t, results)
			assert.Zero(t, models.modelLookupCount(), "no model metadata call before document validation")
			assert.Zero(t, models.embeddingLookupCount())
			assert.Zero(t, models.embedCount())
			assert.Zero(t, fixture.totalRetrieveCalls())
		})
	}
}

func TestWebSearchDocumentScopeDocumentsNoneSkipsModelAndRetrieval(t *testing.T) {
	models := newWebEmbeddingRecordingModelService()
	models.addModel("m-a", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{1, 1, 1})
	models.addModel("m-b", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{1, 1, 1})
	kbs := map[string]*types.KnowledgeBase{
		"a": newVectorOnlyScopeKB("a", 1, "m-a"),
		"b": newVectorOnlyScopeKB("b", 2, "m-b"),
	}
	documents := map[string]*types.Knowledge{
		"doc-a": webScopeDocument("doc-a", 1, "a"),
		"doc-b": webScopeDocument("doc-b", 2, "b"),
	}
	policy := webQAPolicy{
		"a": {Mode: access.WebDocumentsNone},
		"b": {Mode: access.WebDocumentsSelected, IDs: []string{"doc-b"}},
	}
	fixture := newWebScopeTestFixtureWithPolicy(t, models, kbs, policy, documents, "a", "b")

	results, err := fixture.svc.HybridSearch(fixture.ctx, "a", types.SearchParams{
		QueryText: "q", KnowledgeBaseIDs: []string{"a", "b"}, DisableKeywordsMatch: true,
	})
	require.NoError(t, err)
	require.Empty(t, results)

	assert.Zero(t, fixture.engines["a"].retrieveCalls.Load(),
		"WebDocumentsNone branch must not retrieve")
	lookups := models.modelLookupsSnapshot()
	require.Len(t, lookups, 1)
	assert.Equal(t, "m-b", lookups[0].modelID,
		"WebDocumentsNone branch must not resolve model metadata")
	assert.Equal(t, 1, models.embedCount())
	embeds := models.embedsSnapshot()
	require.Len(t, embeds, 1)
	assert.Equal(t, "m-b", embeds[0].modelID)
	bRecords := fixture.engines["b"].recordsFor(types.VectorRetrieverType)
	require.Len(t, bRecords, 1)
	assert.Equal(t, []string{"doc-b"}, bRecords[0].params.KnowledgeIDs,
		"selected ACL prefilter must reach the active branch driver")
	assert.Equal(t, uint64(2), types.MustTenantIDFromContext(bRecords[0].ctx))
}

func TestWebSearchDocumentScopeCompatibleActiveBranchesShareOneVector(t *testing.T) {
	models := newWebEmbeddingRecordingModelService()
	models.addModel("m-a", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{4, 5, 6})
	models.addModel("m-b", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{4, 5, 6})
	kbs := map[string]*types.KnowledgeBase{
		"a": newVectorOnlyScopeKB("a", 1, "m-a"),
		"b": newVectorOnlyScopeKB("b", 2, "m-b"),
	}
	documents := map[string]*types.Knowledge{
		"doc-a": webScopeDocument("doc-a", 1, "a"),
		"doc-b": webScopeDocument("doc-b", 2, "b"),
	}
	policy := webQAPolicy{
		"a": {Mode: access.WebDocumentsSelected, IDs: []string{"doc-a"}},
		"b": {Mode: access.WebDocumentsSelected, IDs: []string{"doc-b"}},
	}
	fixture := newWebScopeTestFixtureWithPolicy(t, models, kbs, policy, documents, "a", "b")

	results, err := fixture.svc.HybridSearch(fixture.ctx, "a", types.SearchParams{
		QueryText: "q", KnowledgeBaseIDs: []string{"a", "b"}, DisableKeywordsMatch: true,
	})
	require.NoError(t, err)
	require.Empty(t, results)

	require.Equal(t, 1, models.embedCount(), "compatible active branches share one query vector")
	embeds := models.embedsSnapshot()
	require.Len(t, embeds, 1)
	assert.Equal(t, "m-a", embeds[0].modelID, "active primary is the deterministic representative")
	assert.Equal(t, 2, models.modelLookupCount())
	assert.Equal(t, 1, models.embeddingLookupCount())

	aRecords := fixture.engines["a"].recordsFor(types.VectorRetrieverType)
	bRecords := fixture.engines["b"].recordsFor(types.VectorRetrieverType)
	require.Len(t, aRecords, 1)
	require.Len(t, bRecords, 1)
	assert.Equal(t, []string{"doc-a"}, aRecords[0].params.KnowledgeIDs)
	assert.Equal(t, []string{"doc-b"}, bRecords[0].params.KnowledgeIDs)
	assert.Equal(t, []float32{4, 5, 6}, aRecords[0].params.Embedding)
	assert.Equal(t, []float32{4, 5, 6}, bRecords[0].params.Embedding)
	fixture.assertIdentityPreserved(embeds[0].ctx, t, "shared embed")
	fixture.assertIdentityPreserved(aRecords[0].ctx, t, "retrieve a")
	fixture.assertIdentityPreserved(bRecords[0].ctx, t, "retrieve b")
}
