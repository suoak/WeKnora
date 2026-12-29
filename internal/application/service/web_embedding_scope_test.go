package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/models/embedding"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type webScopeTestMarkerKey struct{}

type webScopeModelLookup struct {
	modelID string
	ctx     context.Context
}

type webScopeEmbeddingLookup struct {
	kind     string
	modelID  string
	tenantID uint64
}

type webScopeEmbedRecord struct {
	modelID   string
	queryText string
	ctx       context.Context
}

type webScopeTestEmbedder struct {
	embedding.Embedder
	service    *webEmbeddingRecordingModelService
	modelID    string
	name       string
	dimensions int
	vector     []float32
	err        error
}

func (e *webScopeTestEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	e.service.recordEmbed(ctx, e.modelID, text)
	if e.err != nil {
		return nil, e.err
	}
	return append([]float32(nil), e.vector...), nil
}

func (e *webScopeTestEmbedder) GetModelName() string { return e.name }
func (e *webScopeTestEmbedder) GetDimensions() int   { return e.dimensions }
func (e *webScopeTestEmbedder) GetModelID() string   { return e.modelID }

type webEmbeddingRecordingModelService struct {
	interfaces.ModelService
	mu               sync.Mutex
	models           map[string]*types.Model
	embedders        map[string]embedding.Embedder
	modelLookups     []webScopeModelLookup
	embeddingLookups []webScopeEmbeddingLookup
	embeds           []webScopeEmbedRecord
}

func newWebEmbeddingRecordingModelService() *webEmbeddingRecordingModelService {
	return &webEmbeddingRecordingModelService{
		models:    map[string]*types.Model{},
		embedders: map[string]embedding.Embedder{},
	}
}

func (s *webEmbeddingRecordingModelService) addModel(id, baseURL, apiKey, vectorName string, vector []float32) {
	s.addModelWithEmbedError(id, baseURL, apiKey, vectorName, vector, nil)
}

func (s *webEmbeddingRecordingModelService) addModelWithEmbedError(id, baseURL, apiKey,
	name string, vector []float32, err error,
) {
	s.models[id] = &types.Model{
		ID: id, Name: name, Type: types.ModelTypeEmbedding, Source: types.ModelSourceRemote,
		Parameters: types.ModelParameters{BaseURL: baseURL, APIKey: apiKey},
	}
	s.embedders[id] = &webScopeTestEmbedder{
		service: s, modelID: id, name: name, dimensions: len(vector), vector: vector, err: err,
	}
}

func (s *webEmbeddingRecordingModelService) addEmbedderWithoutModel(
	id, name string, vector []float32, err error,
) {
	s.embedders[id] = &webScopeTestEmbedder{
		service: s, modelID: id, name: name, dimensions: len(vector), vector: vector, err: err,
	}
}

func (s *webEmbeddingRecordingModelService) recordEmbed(ctx context.Context, modelID string, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.embeds = append(s.embeds, webScopeEmbedRecord{modelID: modelID, ctx: ctx, queryText: text})
}

func (s *webEmbeddingRecordingModelService) GetModelByID(ctx context.Context, id string) (*types.Model, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.modelLookups = append(s.modelLookups, webScopeModelLookup{modelID: id, ctx: ctx})
	if model := s.models[id]; model != nil {
		return model, nil
	}
	return nil, fmt.Errorf("model %s not found", id)
}

func (s *webEmbeddingRecordingModelService) lookupEmbedder(kind, id string, tenant uint64) (embedding.Embedder, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.embeddingLookups = append(s.embeddingLookups, webScopeEmbeddingLookup{
		kind: kind, modelID: id, tenantID: tenant,
	})
	if embedder := s.embedders[id]; embedder != nil {
		return embedder, nil
	}
	return nil, fmt.Errorf("embedding model %s not available", id)
}

func (s *webEmbeddingRecordingModelService) GetEmbeddingModel(_ context.Context,
	id string,
) (embedding.Embedder, error) {
	return s.lookupEmbedder("same-tenant", id, 0)
}

func (s *webEmbeddingRecordingModelService) GetEmbeddingModelForTenant(_ context.Context,
	id string, tenantID uint64,
) (embedding.Embedder, error) {
	return s.lookupEmbedder("cross-tenant", id, tenantID)
}

func (s *webEmbeddingRecordingModelService) modelLookupCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.modelLookups)
}

func (s *webEmbeddingRecordingModelService) embeddingLookupCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.embeddingLookups)
}

func (s *webEmbeddingRecordingModelService) embedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.embeds)
}

func (s *webEmbeddingRecordingModelService) embedsSnapshot() []webScopeEmbedRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]webScopeEmbedRecord(nil), s.embeds...)
}

func (s *webEmbeddingRecordingModelService) modelLookupsSnapshot() []webScopeModelLookup {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]webScopeModelLookup(nil), s.modelLookups...)
}

type webScopeRetrieveRecord struct {
	ctx    context.Context
	params types.RetrieveParams
}

type webScopeRecordingEngine struct {
	fakeRetrieveEngineService
	mu                   sync.Mutex
	records              []webScopeRetrieveRecord
	mutateEmbedding      bool
	enforceDocumentGuard bool
	afterMutation        func()
	waitBeforeRecord     <-chan struct{}
	resultFor            func(types.RetrieveParams) []*types.IndexWithScore
}

func newWebScopeRecordingEngine() *webScopeRecordingEngine {
	return &webScopeRecordingEngine{fakeRetrieveEngineService: fakeRetrieveEngineService{
		engineType: types.PostgresRetrieverEngineType,
		support: []types.RetrieverType{
			types.VectorRetrieverType,
			types.KeywordsRetrieverType,
		},
	}}
}

func (e *webScopeRecordingEngine) Retrieve(ctx context.Context,
	p types.RetrieveParams,
) ([]*types.RetrieveResult, error) {
	if e.enforceDocumentGuard {
		var err error
		p, err = access.GuardDocumentRetrieval(ctx, e.EngineType(), p)
		if err != nil {
			return nil, err
		}
	}
	if e.waitBeforeRecord != nil {
		<-e.waitBeforeRecord
	}
	e.retrieveCalls.Add(1)
	snapshot := p
	snapshot.Embedding = append([]float32(nil), p.Embedding...)
	snapshot.KnowledgeBaseIDs = append([]string(nil), p.KnowledgeBaseIDs...)
	e.mu.Lock()
	e.records = append(e.records, webScopeRetrieveRecord{ctx: ctx, params: snapshot})
	e.mu.Unlock()
	if e.mutateEmbedding && len(p.Embedding) > 0 {
		p.Embedding[0] = -1
	}
	if e.afterMutation != nil {
		e.afterMutation()
	}
	var hits []*types.IndexWithScore
	if e.resultFor != nil {
		hits = e.resultFor(p)
	}
	return []*types.RetrieveResult{{
		RetrieverEngineType: types.PostgresRetrieverEngineType,
		RetrieverType:       p.RetrieverType,
		Results:             hits,
	}}, nil
}

func (e *webScopeRecordingEngine) recordsFor(retriever types.RetrieverType) []webScopeRetrieveRecord {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]webScopeRetrieveRecord, 0, len(e.records))
	for _, record := range e.records {
		if record.params.RetrieverType == retriever {
			out = append(out, record)
		}
	}
	return out
}

type webScopeKBRepo struct {
	*fakeKBRepo
}

type webScopeKnowledgeRepo struct {
	interfaces.KnowledgeRepository
	docs *webQADocuments
}

func (r *webScopeKnowledgeRepo) GetKnowledgeByIDOnly(ctx context.Context,
	id string,
) (*types.Knowledge, error) {
	if r == nil || r.docs == nil {
		return nil, access.ErrNotFound
	}
	return r.docs.GetKnowledgeByIDOnly(ctx, id)
}

func (r *webScopeKBRepo) GetKnowledgeBaseByID(_ context.Context, id string) (*types.KnowledgeBase, error) {
	row := r.rows[id]
	if row == nil {
		return nil, fmt.Errorf("knowledge base %s not found", id)
	}
	clone := *row
	return &clone, nil
}

func (r *webScopeKBRepo) GetKnowledgeBaseByIDs(_ context.Context, ids []string) ([]*types.KnowledgeBase, error) {
	out := make([]*types.KnowledgeBase, 0, len(ids))
	for _, id := range ids {
		if row := r.rows[id]; row != nil {
			clone := *row
			out = append(out, &clone)
		}
	}
	return out, nil
}

type webScopeTestFixture struct {
	ctx       context.Context
	svc       *knowledgeBaseService
	modelSvc  *webEmbeddingRecordingModelService
	repo      *webScopeKBRepo
	engines   map[string]*webScopeRecordingEngine
	caller    types.Caller
	principal types.Principal
	user      *types.User
	marker    string
}

func newVectorScopeKB(id string, tenant uint64, modelID string) *types.KnowledgeBase {
	storeID := "store-" + id
	return &types.KnowledgeBase{
		ID: id, TenantID: tenant, Type: types.KnowledgeBaseTypeDocument,
		EmbeddingModelID: modelID, VectorStoreID: &storeID,
		IndexingStrategy: types.IndexingStrategy{VectorEnabled: true, KeywordEnabled: true},
	}
}

func newVectorOnlyScopeKB(id string, tenant uint64, modelID string) *types.KnowledgeBase {
	storeID := "store-" + id
	return &types.KnowledgeBase{
		ID: id, TenantID: tenant, Type: types.KnowledgeBaseTypeDocument,
		EmbeddingModelID: modelID, VectorStoreID: &storeID,
		IndexingStrategy: types.IndexingStrategy{VectorEnabled: true},
	}
}

func newKeywordScopeKB(id string, tenant uint64, modelID string) *types.KnowledgeBase {
	storeID := "store-" + id
	return &types.KnowledgeBase{
		ID: id, TenantID: tenant, Type: types.KnowledgeBaseTypeDocument,
		EmbeddingModelID: modelID, VectorStoreID: &storeID,
		IndexingStrategy: types.IndexingStrategy{KeywordEnabled: true},
	}
}

func newWikiScopeKB(id string, tenant uint64) *types.KnowledgeBase {
	storeID := "store-" + id
	return &types.KnowledgeBase{
		ID: id, TenantID: tenant, Type: types.KnowledgeBaseTypeDocument,
		VectorStoreID:    &storeID,
		IndexingStrategy: types.IndexingStrategy{WikiEnabled: true},
	}
}

func newWebScopeTestFixture(t *testing.T, models *webEmbeddingRecordingModelService,
	kbs map[string]*types.KnowledgeBase, authorizedIDs ...string,
) *webScopeTestFixture {
	t.Helper()
	return newWebScopeTestFixtureWithPolicy(t, models, kbs, webQAPolicy{}, nil, authorizedIDs...)
}

func newWebScopeTestFixtureWithPolicy(t *testing.T, models *webEmbeddingRecordingModelService,
	kbs map[string]*types.KnowledgeBase, policy webQAPolicy,
	documents map[string]*types.Knowledge, authorizedIDs ...string,
) *webScopeTestFixture {
	t.Helper()
	require.NotNil(t, models)

	user := &types.User{ID: "web-user", IsActive: true}
	caller := types.Caller{UserID: user.ID, TenantID: 1, Role: types.TenantRoleViewer}
	principal := types.Principal{Type: types.PrincipalWebUser, ID: user.ID}
	ctx := types.WithCaller(context.Background(), caller)
	ctx = types.WithPrincipal(ctx, principal)
	ctx = types.WithExecutionTenant(ctx, 1)
	resolver := access.NewWebWorkspaceAccessResolver(webQAUser{user: user}, webQAMembers{}, webQATenants{})
	ws, err := resolver.Resolve(ctx, &types.KnowledgeScope{
		Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
	})
	require.NoError(t, err)
	ctx, err = ws.Context(ctx)
	require.NoError(t, err)

	ctx = access.WithSharedAgent(ctx, &types.CustomAgent{
		ID: "shared-agent", TenantID: 1,
		Config: types.CustomAgentConfig{KBSelectionMode: "all"},
	})
	ctx = types.WithSessionID(ctx, "session-web-scope")
	ctx = context.WithValue(ctx, types.SessionTenantIDContextKey, uint64(2))
	ctx = types.WithSandboxTenantID(ctx, 4)
	const marker = "chat-model-owner-marker"
	ctx = context.WithValue(ctx, webScopeTestMarkerKey{}, marker)
	// Chat-model execution may borrow another tenant; the caller must remain
	// the authenticated Web user and KB branches must re-scope only execution.
	req := &types.PipelineRequest{ChatModelID: "chat-model", ChatModelTenantID: 3}
	ctx = req.ChatModelContext(ctx)

	lookup := &webQAKBs{rows: map[string]*types.KnowledgeBase{}}
	for id, kb := range kbs {
		lookup.rows[id] = kb
	}
	scopeKBs := make([]*types.KnowledgeBase, 0, len(authorizedIDs))
	for _, id := range authorizedIDs {
		kb := kbs[id]
		require.NotNilf(t, kb, "authorized KB %q is missing", id)
		scopeKBs = append(scopeKBs, kb)
	}
	docStore := &webQADocuments{rows: documents}
	if docStore.rows == nil {
		docStore.rows = map[string]*types.Knowledge{}
	}
	scope, err := access.NewWebKnowledgeReadScope(ctx, ws, scopeKBs, lookup, policy, docStore)
	require.NoError(t, err)
	ctx, err = scope.Context(ctx)
	require.NoError(t, err)

	storeIDs := map[string]uint64{}
	engines := map[string]*webScopeRecordingEngine{}
	for _, kb := range kbs {
		if kb.VectorStoreID == nil || *kb.VectorStoreID == "" {
			continue
		}
		storeIDs[*kb.VectorStoreID] = kb.TenantID
		engines[kb.ID] = newWebScopeRecordingEngine()
	}
	byStore := map[string]interfaces.RetrieveEngineService{}
	for id, kb := range kbs {
		if kb.VectorStoreID != nil && *kb.VectorStoreID != "" {
			byStore[*kb.VectorStoreID] = engines[id]
		}
	}
	repo := &webScopeKBRepo{fakeKBRepo: &fakeKBRepo{rows: kbs}}
	svc := &knowledgeBaseService{
		repo:           repo,
		kgRepo:         &webScopeKnowledgeRepo{docs: docStore},
		modelService:   models,
		retrieveEngine: &fakeFanoutRegistry{byStore: byStore},
		ownership:      &fakeOwnership{owned: storeIDs},
	}
	return &webScopeTestFixture{
		ctx: ctx, svc: svc, modelSvc: models, repo: repo, engines: engines,
		caller: caller, principal: principal, user: user, marker: marker,
	}
}

func (f *webScopeTestFixture) assertIdentityPreserved(ctx context.Context, t *testing.T, label string) {
	t.Helper()
	assert.Equal(t, f.caller, types.CallerFromContext(ctx), label+": caller")
	principal, ok := types.PrincipalFromContext(ctx)
	assert.True(t, ok, label+": principal missing")
	assert.Equal(t, f.principal, principal, label+": principal")
	sessionID, ok := types.SessionIDFromContext(ctx)
	assert.True(t, ok, label+": session missing")
	assert.Equal(t, "session-web-scope", sessionID, label+": session")
	sessionTenant, ok := types.SessionTenantIDFromContext(ctx)
	assert.True(t, ok, label+": session tenant missing")
	assert.Equal(t, uint64(2), sessionTenant, label+": session tenant")
	sandboxTenant, ok := types.SandboxTenantIDFromContext(ctx)
	assert.True(t, ok, label+": sandbox tenant missing")
	assert.Equal(t, uint64(4), sandboxTenant, label+": sandbox tenant")
	assert.NotNil(t, ctx.Value(types.SharedAgentGrantContextKey), label+": shared agent grant")
	assert.Equal(t, f.marker, ctx.Value(webScopeTestMarkerKey{}), label+": chat model marker")
}

func (f *webScopeTestFixture) totalRetrieveCalls() int64 {
	var total int64
	for _, engine := range f.engines {
		total += engine.retrieveCalls.Load()
	}
	return total
}

func TestWebEmbeddingScopeSameCompatibleModelEmbedsOnce(t *testing.T) {
	models := newWebEmbeddingRecordingModelService()
	models.addModel("m-a", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{1, 2, 3})
	models.addModel("m-b", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{1, 2, 3})
	models.addModel("m-c", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{1, 2, 3})
	kbs := map[string]*types.KnowledgeBase{
		"a": newVectorOnlyScopeKB("a", 1, "m-a"),
		"b": newVectorOnlyScopeKB("b", 2, "m-b"),
		"c": newVectorOnlyScopeKB("c", 3, "m-c"),
	}
	fixture := newWebScopeTestFixture(t, models, kbs, "a", "b", "c")

	results, err := fixture.svc.HybridSearch(fixture.ctx, "a", types.SearchParams{
		QueryText: "shared query", KnowledgeBaseIDs: []string{"a", "b", "c"},
		DisableKeywordsMatch: true,
	})
	require.NoError(t, err)
	require.Empty(t, results)

	require.Equal(t, 1, models.embedCount(), "compatible KBs must share one query vector")
	embeds := models.embedsSnapshot()
	require.Len(t, embeds, 1)
	assert.Equal(t, "shared query", embeds[0].queryText)
	assert.Equal(t, "m-a", embeds[0].modelID, "primary KB is the deterministic representative")
	require.Equal(t, uint64(1), types.MustTenantIDFromContext(embeds[0].ctx),
		"representative embed executes in the verified primary owner tenant")
	assert.True(t, types.IsEmbedQuery(embeds[0].ctx))
	fixture.assertIdentityPreserved(embeds[0].ctx, t, "embed")

	lookups := models.modelLookupsSnapshot()
	require.Len(t, lookups, 3)
	expectedLookupTenant := map[string]uint64{"m-a": 1, "m-b": 2, "m-c": 3}
	for _, lookup := range lookups {
		deadline, bounded := lookup.ctx.Deadline()
		require.True(t, bounded, "model identity resolution shares the query deadline")
		require.LessOrEqual(t, time.Until(deadline), access.WebKnowledgeSearchTimeout()+2*time.Second)
		assert.Equal(t, expectedLookupTenant[lookup.modelID], types.MustTenantIDFromContext(lookup.ctx),
			"model metadata for %s must load under its owner tenant", lookup.modelID)
		fixture.assertIdentityPreserved(lookup.ctx, t, "model lookup "+lookup.modelID)
	}
	assert.Equal(t, 1, models.embeddingLookupCount())

	for id, tenant := range map[string]uint64{"a": 1, "b": 2, "c": 3} {
		records := fixture.engines[id].recordsFor(types.VectorRetrieverType)
		require.Len(t, records, 1, "vector retrieval for %s", id)
		assert.Equal(t, []float32{1, 2, 3}, records[0].params.Embedding, "branch %s vector", id)
		assert.Equal(t, []string{id}, records[0].params.KnowledgeBaseIDs)
		assert.Equal(t, tenant, types.MustTenantIDFromContext(records[0].ctx),
			"retrieval for %s must execute in its verified owner tenant", id)
		fixture.assertIdentityPreserved(records[0].ctx, t, "retrieve "+id)
		assert.Empty(t, fixture.engines[id].recordsFor(types.KeywordsRetrieverType))
	}
	assert.Equal(t, int64(3), fixture.totalRetrieveCalls())
	parentTenant, ok := types.TenantIDFromContext(fixture.ctx)
	require.True(t, ok)
	assert.Equal(t, uint64(3), parentTenant, "caller chat-model execution scope must not be rewritten")
	assert.Equal(t, uint64(1), types.CallerFromContext(fixture.ctx).TenantID)
}

func TestWebEmbeddingScopeIncompatibleCredentialsDoNotShare(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*webEmbeddingRecordingModelService)
	}{
		{
			name: "different api keys",
			setup: func(models *webEmbeddingRecordingModelService) {
				models.addModel("m-a", "https://embed.example/v1", "key-a", "bge-m3", []float32{1, 1, 1})
				models.addModel("m-b", "https://embed.example/v1", "key-b", "bge-m3", []float32{2, 2, 2})
			},
		},
		{
			name: "different base urls",
			setup: func(models *webEmbeddingRecordingModelService) {
				models.addModel("m-a", "https://embed-a.example/v1", "shared-key", "bge-m3", []float32{1, 1, 1})
				models.addModel("m-b", "https://embed-b.example/v1", "shared-key", "bge-m3", []float32{2, 2, 2})
			},
		},
		{
			name: "different routing headers",
			setup: func(models *webEmbeddingRecordingModelService) {
				models.addModel("m-a", "https://embed.example/v1", "shared-key", "bge-m3", []float32{1, 1, 1})
				models.addModel("m-b", "https://embed.example/v1", "shared-key", "bge-m3", []float32{2, 2, 2})
				models.models["m-a"].Parameters.CustomHeaders = map[string]string{"X-Embed-Route": "route-a"}
				models.models["m-b"].Parameters.CustomHeaders = map[string]string{"X-Embed-Route": "route-b"}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			models := newWebEmbeddingRecordingModelService()
			tc.setup(models)
			kbs := map[string]*types.KnowledgeBase{
				"a": newVectorOnlyScopeKB("a", 1, "m-a"),
				"b": newVectorOnlyScopeKB("b", 2, "m-b"),
			}
			fixture := newWebScopeTestFixture(t, models, kbs, "a", "b")

			results, err := fixture.svc.HybridSearch(fixture.ctx, "a", types.SearchParams{
				QueryText: "q", KnowledgeBaseIDs: []string{"a", "b"}, DisableKeywordsMatch: true,
			})
			require.NoError(t, err)
			require.Empty(t, results)

			require.Equal(t, 2, models.embedCount(), "incompatible identities must embed separately")
			assert.Equal(t, 2, models.modelLookupCount())
			aRecords := fixture.engines["a"].recordsFor(types.VectorRetrieverType)
			bRecords := fixture.engines["b"].recordsFor(types.VectorRetrieverType)
			require.Len(t, aRecords, 1)
			require.Len(t, bRecords, 1)
			assert.Equal(t, []float32{1, 1, 1}, aRecords[0].params.Embedding)
			assert.Equal(t, []float32{2, 2, 2}, bRecords[0].params.Embedding)
			assert.NotEqual(t, aRecords[0].params.Embedding, bRecords[0].params.Embedding)
		})
	}
}

func TestWebEmbeddingScopeUnauthorizedTargetFailsBeforeModelCalls(t *testing.T) {
	cases := []struct {
		name      string
		primaryID string
		ids       []string
	}{
		{name: "unauthorized D", primaryID: "a", ids: []string{"a", "b", "d"}},
		{name: "forged primary not requested", primaryID: "d", ids: []string{"a", "b"}},
		{name: "forged target", primaryID: "a", ids: []string{"a", "ghost"}},
		{name: "forged primary in ids", primaryID: "ghost", ids: []string{"a", "ghost"}},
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
			fixture := newWebScopeTestFixture(t, models, kbs, "a", "b")

			results, err := fixture.svc.HybridSearch(fixture.ctx, tc.primaryID, types.SearchParams{
				QueryText: "q", KnowledgeBaseIDs: tc.ids, DisableKeywordsMatch: true,
			})
			require.ErrorIs(t, err, access.ErrForbidden)
			require.Nil(t, results)
			assert.Zero(t, models.modelLookupCount(), "no model metadata call before owner verification")
			assert.Zero(t, models.embeddingLookupCount())
			assert.Zero(t, models.embedCount())
			assert.Zero(t, fixture.totalRetrieveCalls())
			assert.Zero(t, fixture.engines["d"].retrieveCalls.Load())
		})
	}
}

func TestWebEmbeddingScopePreprovidedVectorIdentityBoundary(t *testing.T) {
	models := newWebEmbeddingRecordingModelService()
	models.addModel("m-a", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{1, 1, 1})
	models.addModel("m-b", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{1, 1, 1})
	models.addModel("m-c", "https://embed.example/v1", "other-secret", "bge-m3", []float32{3, 3, 3})
	kbs := map[string]*types.KnowledgeBase{
		"a": newVectorOnlyScopeKB("a", 1, "m-a"),
		"b": newVectorOnlyScopeKB("b", 2, "m-b"),
		"c": newVectorOnlyScopeKB("c", 3, "m-c"),
	}
	fixture := newWebScopeTestFixture(t, models, kbs, "a", "b", "c")
	precomputed := []float32{9, 8, 7}

	results, err := fixture.svc.HybridSearch(fixture.ctx, "a", types.SearchParams{
		QueryText: "q", QueryEmbedding: precomputed,
		KnowledgeBaseIDs: []string{"a", "b", "c"}, DisableKeywordsMatch: true,
	})
	require.NoError(t, err)
	require.Empty(t, results)

	assert.Equal(t, 1, models.embedCount(), "only the incompatible identity computes a vector")
	embeds := models.embedsSnapshot()
	require.Len(t, embeds, 1)
	assert.Equal(t, "m-c", embeds[0].modelID)
	assert.Equal(t, []float32{9, 8, 7}, precomputed, "caller vector must not be mutated")

	aRecords := fixture.engines["a"].recordsFor(types.VectorRetrieverType)
	bRecords := fixture.engines["b"].recordsFor(types.VectorRetrieverType)
	cRecords := fixture.engines["c"].recordsFor(types.VectorRetrieverType)
	require.Len(t, aRecords, 1)
	require.Len(t, bRecords, 1)
	require.Len(t, cRecords, 1)
	assert.Equal(t, []float32{9, 8, 7}, aRecords[0].params.Embedding)
	assert.Equal(t, []float32{9, 8, 7}, bRecords[0].params.Embedding,
		"compatible primary identity reuses the preprovided vector")
	assert.Equal(t, []float32{3, 3, 3}, cRecords[0].params.Embedding,
		"incompatible identity must compute its own vector")
	for id, record := range map[string]webScopeRetrieveRecord{
		"a": aRecords[0], "b": bRecords[0], "c": cRecords[0],
	} {
		fixture.assertIdentityPreserved(record.ctx, t, "preprovided retrieve "+id)
	}
}

func TestWebEmbeddingScopePreprovidedVectorIgnoredWhenPrimaryIsNotVector(t *testing.T) {
	models := newWebEmbeddingRecordingModelService()
	models.addModel("m-b", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{2, 0, 0})
	models.addModel("m-c", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{2, 0, 0})
	models.addModel("m-kw", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{6, 6, 6})
	kbs := map[string]*types.KnowledgeBase{
		"kw": newKeywordScopeKB("kw", 1, "m-kw"),
		"b":  newVectorOnlyScopeKB("b", 2, "m-b"),
		"c":  newVectorOnlyScopeKB("c", 3, "m-c"),
	}
	fixture := newWebScopeTestFixture(t, models, kbs, "kw", "b", "c")

	results, err := fixture.svc.HybridSearch(fixture.ctx, "kw", types.SearchParams{
		QueryText: "q", QueryEmbedding: []float32{7, 7, 7},
		KnowledgeBaseIDs: []string{"kw", "b", "c"},
	})
	require.NoError(t, err)
	require.Empty(t, results)

	assert.Equal(t, 1, models.embedCount(),
		"compatible vector branches share one computed vector; primary preprovided vector is ignored")
	embeds := models.embedsSnapshot()
	require.Len(t, embeds, 1)
	assert.Equal(t, "m-b", embeds[0].modelID, "first requested vector KB is the representative")
	assert.Equal(t, 1, models.embeddingLookupCount())

	kwRecords := fixture.engines["kw"].recordsFor(types.KeywordsRetrieverType)
	require.Len(t, kwRecords, 1)
	assert.Empty(t, kwRecords[0].params.Embedding, "keyword-only branch must not receive an embedding")
	bRecords := fixture.engines["b"].recordsFor(types.VectorRetrieverType)
	cRecords := fixture.engines["c"].recordsFor(types.VectorRetrieverType)
	require.Len(t, bRecords, 1)
	require.Len(t, cRecords, 1)
	assert.Equal(t, []float32{2, 0, 0}, bRecords[0].params.Embedding)
	assert.Equal(t, []float32{2, 0, 0}, cRecords[0].params.Embedding)
	assert.Empty(t, fixture.engines["kw"].recordsFor(types.VectorRetrieverType))
}

func TestWebEmbeddingScopeUnresolvedIdentityDoesNotReuseVector(t *testing.T) {
	t.Run("unresolved beside resolved", func(t *testing.T) {
		models := newWebEmbeddingRecordingModelService()
		models.addModel("m-a", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{1, 1, 1})
		models.addEmbedderWithoutModel("m-missing", "missing-model", []float32{5, 5, 5}, nil)
		kbs := map[string]*types.KnowledgeBase{
			"a": newVectorOnlyScopeKB("a", 1, "m-a"),
			"b": newVectorOnlyScopeKB("b", 2, "m-missing"),
		}
		fixture := newWebScopeTestFixture(t, models, kbs, "a", "b")

		results, err := fixture.svc.HybridSearch(fixture.ctx, "a", types.SearchParams{
			QueryText: "q", QueryEmbedding: []float32{9, 9, 9},
			KnowledgeBaseIDs: []string{"a", "b"}, DisableKeywordsMatch: true,
		})
		require.NoError(t, err)
		require.Empty(t, results)

		assert.Equal(t, 2, models.modelLookupCount())
		assert.Equal(t, 1, models.embedCount(), "unresolved identity computes its own vector once")
		aRecords := fixture.engines["a"].recordsFor(types.VectorRetrieverType)
		bRecords := fixture.engines["b"].recordsFor(types.VectorRetrieverType)
		require.Len(t, aRecords, 1)
		require.Len(t, bRecords, 1)
		assert.Equal(t, []float32{9, 9, 9}, aRecords[0].params.Embedding)
		assert.Equal(t, []float32{5, 5, 5}, bRecords[0].params.Embedding,
			"unresolved identity must not reuse the primary's preprovided vector")
	})

	t.Run("two unresolved identities are not shared", func(t *testing.T) {
		models := newWebEmbeddingRecordingModelService()
		models.addEmbedderWithoutModel("m-missing", "missing-model", []float32{4, 4, 4}, nil)
		kbs := map[string]*types.KnowledgeBase{
			"b": newVectorOnlyScopeKB("b", 2, "m-missing"),
			"c": newVectorOnlyScopeKB("c", 2, "m-missing"),
		}
		fixture := newWebScopeTestFixture(t, models, kbs, "b", "c")

		results, err := fixture.svc.HybridSearch(fixture.ctx, "b", types.SearchParams{
			QueryText: "q", QueryEmbedding: []float32{9, 9, 9},
			KnowledgeBaseIDs: []string{"b", "c"}, DisableKeywordsMatch: true,
		})
		require.NoError(t, err)
		require.Empty(t, results)

		assert.Equal(t, 1, models.modelLookupCount(), "unique model refs are deduplicated")
		assert.Equal(t, 2, models.embedCount(),
			"unresolved identities must not share a computed vector or seed")
		bRecords := fixture.engines["b"].recordsFor(types.VectorRetrieverType)
		cRecords := fixture.engines["c"].recordsFor(types.VectorRetrieverType)
		require.Len(t, bRecords, 1)
		require.Len(t, cRecords, 1)
		assert.Equal(t, []float32{4, 4, 4}, bRecords[0].params.Embedding)
		assert.Equal(t, []float32{4, 4, 4}, cRecords[0].params.Embedding)
	})
}

func TestWebEmbeddingScopeEmbeddingFailureFailsClosedOnce(t *testing.T) {
	embedErr := errors.New("embedding backend rejected query")
	models := newWebEmbeddingRecordingModelService()
	models.addModelWithEmbedError("m-a", "https://embed.example/v1", "shared-secret", "bge-m3",
		[]float32{1, 1, 1}, embedErr)
	models.addModel("m-b", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{1, 1, 1})
	kbs := map[string]*types.KnowledgeBase{
		"a": newVectorOnlyScopeKB("a", 1, "m-a"),
		"b": newVectorOnlyScopeKB("b", 2, "m-b"),
	}
	fixture := newWebScopeTestFixture(t, models, kbs, "a", "b")

	results, err := fixture.svc.HybridSearch(fixture.ctx, "a", types.SearchParams{
		QueryText: "q", KnowledgeBaseIDs: []string{"a", "b"}, DisableKeywordsMatch: true,
	})
	require.Error(t, err)
	require.ErrorIs(t, err, embedErr)
	require.Contains(t, err.Error(), "knowledge coverage incomplete")
	require.Nil(t, results)
	assert.Equal(t, 1, models.embedCount(), "one shared identity failure must not retry per KB")
	assert.Zero(t, fixture.totalRetrieveCalls(), "failed query vector must not become complete search")
}

func TestWebEmbeddingScopeKeywordOnlyAndNoVectorPathsDoNotEmbed(t *testing.T) {
	t.Run("keyword only and wiki only", func(t *testing.T) {
		models := newWebEmbeddingRecordingModelService()
		models.addModel("m-kw", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{6, 6, 6})
		kbs := map[string]*types.KnowledgeBase{
			"kw":   newKeywordScopeKB("kw", 1, "m-kw"),
			"wiki": newWikiScopeKB("wiki", 2),
		}
		fixture := newWebScopeTestFixture(t, models, kbs, "kw", "wiki")

		results, err := fixture.svc.HybridSearch(fixture.ctx, "kw", types.SearchParams{
			QueryText: "q", QueryEmbedding: []float32{7, 7, 7},
			KnowledgeBaseIDs: []string{"kw", "wiki"},
		})
		require.NoError(t, err)
		require.Empty(t, results)

		assert.Zero(t, models.modelLookupCount())
		assert.Zero(t, models.embeddingLookupCount())
		assert.Zero(t, models.embedCount())
		kwRecords := fixture.engines["kw"].recordsFor(types.KeywordsRetrieverType)
		require.Len(t, kwRecords, 1)
		assert.Empty(t, kwRecords[0].params.Embedding)
		assert.Empty(t, fixture.engines["kw"].recordsFor(types.VectorRetrieverType))
		assert.Zero(t, fixture.engines["wiki"].retrieveCalls.Load())
	})

	t.Run("disable vector match", func(t *testing.T) {
		models := newWebEmbeddingRecordingModelService()
		models.addModel("m-a", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{1, 1, 1})
		models.addModel("m-b", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{1, 1, 1})
		kbs := map[string]*types.KnowledgeBase{
			"a": newVectorScopeKB("a", 1, "m-a"),
			"b": newVectorScopeKB("b", 2, "m-b"),
		}
		fixture := newWebScopeTestFixture(t, models, kbs, "a", "b")

		results, err := fixture.svc.HybridSearch(fixture.ctx, "a", types.SearchParams{
			QueryText: "q", QueryEmbedding: []float32{9, 9, 9},
			KnowledgeBaseIDs: []string{"a", "b"}, DisableVectorMatch: true,
		})
		require.NoError(t, err)
		require.Empty(t, results)

		assert.Zero(t, models.modelLookupCount())
		assert.Zero(t, models.embeddingLookupCount())
		assert.Zero(t, models.embedCount())
		for id := range kbs {
			records := fixture.engines[id].recordsFor(types.KeywordsRetrieverType)
			require.Len(t, records, 1, "keyword retrieval for %s", id)
			assert.Empty(t, records[0].params.Embedding)
			assert.Empty(t, fixture.engines[id].recordsFor(types.VectorRetrieverType))
		}
	})
}

func TestWebEmbeddingScopeCacheCopiesVectorsPerBranch(t *testing.T) {
	cache := newWebEmbeddingCache()
	const key = "embedding:v2:test-identity"
	original := []float32{1, 2, 3}
	cache.seed(key, original)
	original[0] = 99

	first, err := cache.get(key, func() ([]float32, error) {
		t.Fatal("seeded cache must not compute a vector")
		return nil, nil
	})
	require.NoError(t, err)
	require.Equal(t, []float32{1, 2, 3}, first, "seed must snapshot the caller vector")

	first[0] = -7
	second, err := cache.get(key, func() ([]float32, error) {
		t.Fatal("cached cache must not compute a vector")
		return nil, nil
	})
	require.NoError(t, err)
	assert.Equal(t, []float32{1, 2, 3}, second,
		"each branch must receive its own copy of the cached vector")

	loadErr := errors.New("cached failure")
	loads := 0
	failing := newWebEmbeddingCache()
	for range 3 {
		_, err := failing.get("embedding:v2:fail", func() ([]float32, error) {
			loads++
			return nil, loadErr
		})
		require.ErrorIs(t, err, loadErr)
	}
	assert.Equal(t, 1, loads, "cached identity failure must not retry within the call")

	emptyLoads := 0
	_, err = failing.get("embedding:v2:empty", func() ([]float32, error) {
		emptyLoads++
		return nil, nil
	})
	require.ErrorIs(t, err, errWebQueryEmbeddingEmpty)
	_, err = failing.get("embedding:v2:empty", func() ([]float32, error) {
		emptyLoads++
		return []float32{1, 1, 1}, nil
	})
	require.ErrorIs(t, err, errWebQueryEmbeddingEmpty)
	assert.Equal(t, 1, emptyLoads)
}

// --- strict Web same-tenant grouping and timeout budget contracts -----------

// webScopeGroupEngine records every Retrieve call with its KB IDs and context
// deadline so grouping can be asserted without any real store or model.
func TestWebStrictSearchGroupsSameTenantSameModelAndFilter(t *testing.T) {
	models := newWebEmbeddingRecordingModelService()
	for _, id := range []string{"m-a", "m-b"} {
		models.addModel(id, "https://embed.example/v1", "shared-secret", "bge-m3", []float32{1, 2, 3})
	}
	// Sub-case A: same tenant + same model + same filter + same store are
	// merged into one retrieval; other tenants and explicit document filters are
	// never merged with the full-KB group.
	t.Run("same tenant model filter merged; cross-tenant and mixed filter kept separate", func(t *testing.T) {
		sharedStore := "store-t1"
		t1a := newVectorOnlyScopeKB("t1a", 1, "m-a")
		t1a.VectorStoreID = &sharedStore
		t1b := newVectorOnlyScopeKB("t1b", 1, "m-a")
		t1b.VectorStoreID = &sharedStore
		kbs := map[string]*types.KnowledgeBase{
			"t1a": t1a,
			"t1b": t1b,
			"t2a": newVectorOnlyScopeKB("t2a", 2, "m-b"),
			"t1c": newVectorOnlyScopeKB("t1c", 1, "m-a"),
		}
		documents := map[string]*types.Knowledge{
			"doc-t1c": {ID: "doc-t1c", TenantID: 1, KnowledgeBaseID: "t1c"},
		}
		policy := webQAPolicy{
			"t1c": {Mode: access.WebDocumentsSelected, IDs: []string{"doc-t1c"}},
		}
		fixture := newWebScopeTestFixtureWithPolicy(t, models, kbs, policy, documents,
			"t1a", "t1b", "t2a", "t1c")
		_, err := fixture.svc.HybridSearch(fixture.ctx, "t1a", types.SearchParams{
			QueryText: "q", KnowledgeBaseIDs: []string{"t1a", "t1b", "t2a", "t1c"},
			DisableKeywordsMatch: true,
		})
		require.NoError(t, err)

		var sharedRecords []webScopeRetrieveRecord
		for _, engine := range fixture.engines {
			for _, rec := range engine.recordsFor(types.VectorRetrieverType) {
				if slices.Contains(rec.params.KnowledgeBaseIDs, "t1a") ||
					slices.Contains(rec.params.KnowledgeBaseIDs, "t1b") {
					sharedRecords = append(sharedRecords, rec)
				}
			}
		}
		require.Len(t, sharedRecords, 2,
			"shared store/model keeps one document authorization branch per KB")
		var searched []string
		for _, rec := range sharedRecords {
			require.Len(t, rec.params.KnowledgeBaseIDs, 1)
			searched = append(searched, rec.params.KnowledgeBaseIDs...)
			require.Empty(t, rec.params.KnowledgeIDs)
			require.Equal(t, uint64(1), types.MustTenantIDFromContext(rec.ctx))
		}
		require.ElementsMatch(t, []string{"t1a", "t1b"}, searched)

		// t1c has an explicit selected-document filter: never merged into the
		// full-KB group (no widening) and stays in tenant 1.
		cRecords := fixture.engines["t1c"].recordsFor(types.VectorRetrieverType)
		require.Len(t, cRecords, 1)
		require.Equal(t, []string{"t1c"}, cRecords[0].params.KnowledgeBaseIDs)
		require.Equal(t, []string{"doc-t1c"}, cRecords[0].params.KnowledgeIDs)
		require.Equal(t, uint64(1), types.MustTenantIDFromContext(cRecords[0].ctx))

		// t2a is in another tenant and is never merged with tenant-1 KBs.
		dRecords := fixture.engines["t2a"].recordsFor(types.VectorRetrieverType)
		require.Len(t, dRecords, 1)
		require.Equal(t, []string{"t2a"}, dRecords[0].params.KnowledgeBaseIDs)
		require.Equal(t, uint64(2), types.MustTenantIDFromContext(dRecords[0].ctx))
		assert.Equal(t, 1, models.embedCount(),
			"same tenant/model/full-KB group shares one query embedding")
	})

	t.Run("each group executes in its own KB owner tenant", func(t *testing.T) {
		kbs := map[string]*types.KnowledgeBase{
			"t1a": newVectorOnlyScopeKB("t1a", 1, "m-a"),
			"t2a": newVectorOnlyScopeKB("t2a", 2, "m-b"),
		}
		fixture := newWebScopeTestFixture(t, models, kbs, "t1a", "t2a")
		_, err := fixture.svc.HybridSearch(fixture.ctx, "t1a", types.SearchParams{
			QueryText: "q", KnowledgeBaseIDs: []string{"t1a", "t2a"}, DisableKeywordsMatch: true,
		})
		require.NoError(t, err)
		require.Equal(t, uint64(1), types.MustTenantIDFromContext(
			fixture.engines["t1a"].recordsFor(types.VectorRetrieverType)[0].ctx))
		require.Equal(t, uint64(2), types.MustTenantIDFromContext(
			fixture.engines["t2a"].recordsFor(types.VectorRetrieverType)[0].ctx))
	})

	t.Run("unresolved embedding identity is never shared across KBs", func(t *testing.T) {
		kbs := map[string]*types.KnowledgeBase{
			"u1": newVectorOnlyScopeKB("u1", 1, "missing-model"),
			"u2": newVectorOnlyScopeKB("u2", 1, "missing-model"),
		}
		unresolved := newWebEmbeddingRecordingModelService()
		unresolved.addEmbedderWithoutModel("missing-model", "missing", []float32{4, 4, 4}, nil)
		fixture := newWebScopeTestFixture(t, unresolved, kbs, "u1", "u2")
		_, err := fixture.svc.HybridSearch(fixture.ctx, "u1", types.SearchParams{
			QueryText: "q", KnowledgeBaseIDs: []string{"u1", "u2"}, DisableKeywordsMatch: true,
		})
		require.NoError(t, err)
		require.Len(t, fixture.engines["u1"].recordsFor(types.VectorRetrieverType), 1)
		require.Len(t, fixture.engines["u2"].recordsFor(types.VectorRetrieverType), 1)
		assert.Equal(t, 2, unresolved.embedCount(),
			"unresolved identities must not share a query vector even in one tenant")
	})
}

func TestWebStrictSearchBudgetAndTimeoutClassification(t *testing.T) {
	models := newWebEmbeddingRecordingModelService()
	models.addModel("m-a", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{1, 2, 3})
	models.addModel("m-b", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{1, 2, 3})

	t.Run("configured budget replaces the old hard-coded 30s", func(t *testing.T) {
		t.Setenv(access.WebKnowledgeSearchTimeoutEnv, "77")
		kbs := map[string]*types.KnowledgeBase{
			"t1a": newVectorOnlyScopeKB("t1a", 1, "m-a"),
			"t2a": newVectorOnlyScopeKB("t2a", 2, "m-b"),
		}
		fixture := newWebScopeTestFixture(t, models, kbs, "t1a", "t2a")
		start := time.Now()
		_, err := fixture.svc.HybridSearch(fixture.ctx, "t1a", types.SearchParams{
			QueryText: "q", KnowledgeBaseIDs: []string{"t1a", "t2a"}, DisableKeywordsMatch: true,
		})
		require.NoError(t, err)
		for _, id := range []string{"t1a", "t2a"} {
			record := fixture.engines[id].recordsFor(types.VectorRetrieverType)[0]
			deadline, ok := record.ctx.Deadline()
			require.True(t, ok)
			require.Greater(t, deadline.Sub(start), 40*time.Second,
				"configured 77s budget must not remain the old hard-coded 30s")
			require.LessOrEqual(t, deadline.Sub(start), 77*time.Second+2*time.Second)
		}
	})

	t.Run("strict coverage timeout keeps fail-closed and a distinct error", func(t *testing.T) {
		models := newWebEmbeddingRecordingModelService()
		models.addModelWithEmbedError("m-a", "https://embed.example/v1", "shared-secret", "bge-m3",
			[]float32{1, 1, 1}, context.DeadlineExceeded)
		models.addModel("m-b", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{1, 1, 1})
		kbs := map[string]*types.KnowledgeBase{
			"t1a": newVectorOnlyScopeKB("t1a", 1, "m-a"),
			"t2a": newVectorOnlyScopeKB("t2a", 2, "m-b"),
		}
		fixture := newWebScopeTestFixture(t, models, kbs, "t1a", "t2a")
		results, err := fixture.svc.HybridSearch(fixture.ctx, "t1a", types.SearchParams{
			QueryText: "q", KnowledgeBaseIDs: []string{"t1a", "t2a"}, DisableKeywordsMatch: true,
		})
		require.Error(t, err)
		require.Nil(t, results)
		require.True(t, access.IsWebKnowledgeCoverageTimeout(err), "deadline cause must classify as timeout: %v", err)
		require.ErrorIs(t, err, access.ErrWebKnowledgeCoverageTimeout)
		require.ErrorIs(t, err, access.ErrWebKnowledgeCoverageIncomplete)
		require.Zero(t, fixture.totalRetrieveCalls(),
			"a timeout-coverage failure must not return partial results as complete")
	})

	t.Run("non-timeout failure keeps access-denied coverage classification", func(t *testing.T) {
		models := newWebEmbeddingRecordingModelService()
		models.addModelWithEmbedError("m-a", "https://embed.example/v1", "shared-secret", "bge-m3",
			[]float32{1, 1, 1}, errors.New("embedding backend rejected"))
		models.addModel("m-b", "https://embed.example/v1", "shared-secret", "bge-m3", []float32{1, 1, 1})
		kbs := map[string]*types.KnowledgeBase{
			"t1a": newVectorOnlyScopeKB("t1a", 1, "m-a"),
			"t2a": newVectorOnlyScopeKB("t2a", 2, "m-b"),
		}
		fixture := newWebScopeTestFixture(t, models, kbs, "t1a", "t2a")
		_, err := fixture.svc.HybridSearch(fixture.ctx, "t1a", types.SearchParams{
			QueryText: "q", KnowledgeBaseIDs: []string{"t1a", "t2a"}, DisableKeywordsMatch: true,
		})
		require.Error(t, err)
		require.False(t, access.IsWebKnowledgeCoverageTimeout(err),
			"a non-deadline failure must not be relabeled coverage_timeout: %v", err)
		require.ErrorIs(t, err, access.ErrWebKnowledgeCoverageIncomplete)
	})

	t.Run("short parent deadline wins over configured budget", func(t *testing.T) {
		t.Setenv(access.WebKnowledgeSearchTimeoutEnv, "90")
		kbs := map[string]*types.KnowledgeBase{
			"t1a": newVectorOnlyScopeKB("t1a", 1, "m-a"),
			"t2a": newVectorOnlyScopeKB("t2a", 2, "m-b"),
		}
		fixture := newWebScopeTestFixture(t, models, kbs, "t1a", "t2a")
		parent, cancel := context.WithTimeout(fixture.ctx, 25*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, _ = fixture.svc.HybridSearch(parent, "t1a", types.SearchParams{
			QueryText: "q", KnowledgeBaseIDs: []string{"t1a", "t2a"}, DisableKeywordsMatch: true,
		})
		require.Less(t, time.Since(start), 3*time.Second)
	})
}
