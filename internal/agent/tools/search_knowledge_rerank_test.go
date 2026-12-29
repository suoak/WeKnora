package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/models/rerank"
	"github.com/Tencent/WeKnora/internal/reranking"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// stubReranker returns canned scores (or an error) without any network call.
type stubReranker struct {
	scores    []float64
	err       error
	calls     int
	documents []string
}

func (s *stubReranker) Rerank(
	_ context.Context, _ string, documents []string,
) ([]rerank.RankResult, error) {
	s.calls++
	s.documents = documents
	if s.err != nil {
		return nil, s.err
	}
	out := make([]rerank.RankResult, 0, len(documents))
	for i := range documents {
		score := 0.0
		if i < len(s.scores) {
			score = s.scores[i]
		}
		out = append(out, rerank.RankResult{Index: i, RelevanceScore: score})
	}
	return out, nil
}

func (s *stubReranker) GetModelName() string { return "stub-rerank" }
func (s *stubReranker) GetModelID() string   { return "stub-rerank-id" }

func newRerankTestTool(model rerank.Reranker) *SearchKnowledgeTool {
	return &SearchKnowledgeTool{
		rerankModel: model,
		config: &config.Config{
			Conversation: &config.ConversationConfig{RerankThreshold: 0.3},
		},
	}
}

func newRerankTestResults() []*searchResultWithMeta {
	return []*searchResultWithMeta{
		{SearchResult: &types.SearchResult{ID: "c1", Content: "alpha", Score: 0.02}},
		{SearchResult: &types.SearchResult{ID: "c2", Content: "beta", Score: 0.01}},
	}
}

// A rerank API failure must degrade to the raw retrieval order rather than
// dropping the recall set or re-scoring it with a chat model.
func TestRerankResults_modelErrorKeepsRawResults(t *testing.T) {
	t.Parallel()
	model := &stubReranker{err: errors.New("upstream 500")}
	tool := newRerankTestTool(model)
	results := newRerankTestResults()

	out, err := tool.rerankResults(context.Background(), "query", results, false)
	if err != nil {
		t.Fatalf("rerankResults returned error: %v", err)
	}
	if len(out) != len(results) {
		t.Fatalf("expected raw results to be preserved, got %d", len(out))
	}
	for i := range out {
		if out[i] != results[i] {
			t.Fatalf("result %d was replaced: %#v", i, out[i])
		}
	}
	if model.calls != 1 {
		t.Fatalf("expected exactly one rerank call, got %d", model.calls)
	}
}

// Scores below agentRerankFallbackMinScore mean nothing is relevant; the tool
// must return empty instead of resurrecting the candidates.
func TestRerankResults_allBelowFallbackFloorReturnsEmpty(t *testing.T) {
	t.Parallel()
	tool := newRerankTestTool(&stubReranker{scores: []float64{0.10, 0.04}})

	out, err := tool.rerankResults(context.Background(), "query", newRerankTestResults(), false)
	if err != nil {
		t.Fatalf("rerankResults returned error: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("expected no results, got %#v", out)
	}
}

func TestRerankResults_keepsCandidatesAboveThreshold(t *testing.T) {
	t.Parallel()
	tool := newRerankTestTool(&stubReranker{scores: []float64{0.9, 0.05}})

	out, err := tool.rerankResults(context.Background(), "query", newRerankTestResults(), false)
	if err != nil {
		t.Fatalf("rerankResults returned error: %v", err)
	}
	if len(out) != 1 || out[0].ID != "c1" {
		t.Fatalf("expected only the strong candidate, got %#v", out)
	}
}

func TestRerankResults_withoutModelIsPassthrough(t *testing.T) {
	t.Parallel()
	tool := newRerankTestTool(nil)
	results := newRerankTestResults()

	out, err := tool.rerankResults(context.Background(), "query", results, false)
	if err != nil {
		t.Fatalf("rerankResults returned error: %v", err)
	}
	if len(out) != len(results) {
		t.Fatalf("expected passthrough, got %d results", len(out))
	}
}

// Execute must surface rerank_rejected through Data and the empty statement
// when the model scores every retrieved candidate below the fallback floor.
func TestExecuteReportsRerankRejection(t *testing.T) {
	t.Parallel()
	model := &stubReranker{scores: []float64{0.10, 0.04}}
	svc := &stubKnowledgeBaseService{
		results: []*types.SearchResult{
			{
				ID: "c1", Content: "comments section", KnowledgeID: "d1", KnowledgeBaseID: "kb-1",
				KnowledgeTitle: "Show HN: Echo", Score: 0.8,
			},
			{
				ID: "c2", Content: "unrelated notes", KnowledgeID: "d2", KnowledgeBaseID: "kb-1",
				KnowledgeTitle: "Other", Score: 0.7,
			},
		},
	}
	tool := NewSearchKnowledgeTool(
		svc, nil, nil,
		types.SearchTargets{{
			Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-1", TenantID: 1,
		}},
		model,
		&config.Config{Conversation: &config.ConversationConfig{RerankThreshold: 0.3}},
	)
	res, err := tool.Execute(context.Background(), json.RawMessage(
		`{"query":"Why does Echo use open-weight models to cut cost?"}`,
	))
	if err != nil || res == nil || !res.Success {
		t.Fatalf("Execute: res=%+v err=%v", res, err)
	}
	if got, _ := res.Data["rerank_rejected"].(int); got != 2 {
		t.Fatalf("rerank_rejected = %v, want 2; data=%+v", res.Data["rerank_rejected"], res.Data)
	}
	if !strings.Contains(res.Output, "found 2 candidate chunks") ||
		!strings.Contains(res.Output, "Repeating the same query") ||
		!strings.Contains(res.Output, "mode=keyword") {
		t.Fatalf("empty statement = %q", res.Output)
	}
	if strings.Contains(res.Output, "switching mode will not help") {
		t.Fatalf("statement must not forbid a keyword retry: %q", res.Output)
	}
}

func TestExecuteReportsRerankDegradation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		model   *stubReranker
		outcome types.RerankOutcome
	}{
		{"model_error", &stubReranker{err: errors.New("upstream unavailable")}, types.RerankOutcomeModelError},
		{"threshold_degraded", &stubReranker{scores: []float64{0.4}}, types.RerankOutcomeThresholdDegraded},
		{"fallback_top1", &stubReranker{scores: []float64{0.2}}, types.RerankOutcomeFallbackTop1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &stubKnowledgeBaseService{results: []*types.SearchResult{{
				ID: "c1", Content: "verified body", KnowledgeID: "d1", KnowledgeBaseID: "kb-1", Score: 0.8,
			}}}
			tool := NewSearchKnowledgeTool(svc, nil, nil, types.SearchTargets{{
				Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-1", TenantID: 1,
			}}, tc.model, &config.Config{Conversation: &config.ConversationConfig{RerankThreshold: 0.5}})
			result, err := tool.Execute(context.Background(), json.RawMessage(`{"query":"question"}`))
			require.NoError(t, err)
			require.True(t, result.Success)
			require.Equal(t, string(tc.outcome), result.Data["rerank_outcome"])
			require.Equal(t, true, result.Data["rerank_degraded"])
			require.NotEmpty(t, result.Data["results"],
				"degradation retains useful evidence without declaring it complete")
		})
	}
}

func TestRerankThreshold_default(t *testing.T) {
	t.Parallel()
	tool := &SearchKnowledgeTool{}
	if got := tool.rerankThreshold(); got != reranking.DefaultThreshold {
		t.Fatalf("default threshold = %v, want %v", got, reranking.DefaultThreshold)
	}
}

type failingSearchKBService struct {
	stubKnowledgeBaseService
	err error
}

func (s *failingSearchKBService) HybridSearch(
	context.Context, string, types.SearchParams,
) ([]*types.SearchResult, error) {
	return nil, s.err
}

// A search that failed is not an empty search: the model must not read a
// vector-store outage as "the knowledge base has no answer".
func TestExecuteReportsSearchFailure(t *testing.T) {
	t.Parallel()
	tool := NewSearchKnowledgeTool(
		&failingSearchKBService{err: errors.New("vector store unavailable")}, nil, nil,
		types.SearchTargets{{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-1", TenantID: 1}},
		nil, &config.Config{Conversation: &config.ConversationConfig{}},
	)
	res, err := tool.Execute(context.Background(), json.RawMessage(`{"query":"refund policy"}`))
	if err != nil || res == nil {
		t.Fatalf("Execute: res=%+v err=%v", res, err)
	}
	if res.Success || !strings.Contains(res.Error, "vector store unavailable") ||
		!strings.Contains(res.Error, "not evidence") {
		t.Fatalf("failure not reported: %+v", res)
	}
}

// In keyword mode the rerank model orders exact-term hits but does not reject
// them: identifiers score low with rerank models.
func TestRerankResults_keywordModeOrdersWithoutFiltering(t *testing.T) {
	t.Parallel()
	tool := newRerankTestTool(&stubReranker{scores: []float64{0.01, 0.05}})

	out, err := tool.rerankResults(context.Background(), "ERR_4012", newRerankTestResults(), true)
	if err != nil {
		t.Fatalf("rerankResults returned error: %v", err)
	}
	if len(out) != 2 || out[0].ID != "c2" {
		t.Fatalf("expected both hits ordered by model score, got %#v", out)
	}
}

func TestEmptySearchStatementDoesNotSendKeywordModeBackToKeyword(t *testing.T) {
	t.Parallel()
	msg := emptySearchStatement("ERR_4012", map[string]interface{}{"mode": SearchModeKeyword}, 1)
	if strings.Contains(msg, "retry with mode=keyword") {
		t.Fatalf("keyword-mode statement suggests keyword mode: %q", msg)
	}
}

// strictWebFailingKBService reports a strict coverage failure through the
// shared HybridSearch path so the SearchKnowledgeTool classification can be
// tested without any live model or store.
type strictWebFailingKBService struct {
	stubKnowledgeBaseService
	err error
}

func (s *strictWebFailingKBService) HybridSearch(
	context.Context, string, types.SearchParams,
) ([]*types.SearchResult, error) {
	return nil, s.err
}

func strictWebSearchToolContext(t *testing.T) (context.Context, *access.WebKnowledgeReadScope) {
	t.Helper()
	u := &types.User{ID: "strict-user", IsActive: true}
	ctx := types.WithCaller(context.Background(), types.Caller{
		UserID: u.ID, TenantID: 1, Role: types.TenantRoleViewer,
	})
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: u.ID})
	ctx = types.WithExecutionTenant(ctx, 1)
	lookup := &strictToolLookup{
		user: u,
		kb: &types.KnowledgeBase{
			ID: "kb-1", TenantID: 1, Type: types.KnowledgeBaseTypeDocument,
			IndexingStrategy: types.IndexingStrategy{VectorEnabled: true},
		},
	}
	ws, err := access.NewWebWorkspaceAccessResolver(lookup, lookup, lookup).Resolve(
		ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeCurrentWorkspace})
	require.NoError(t, err)
	ctx, err = ws.Context(ctx)
	require.NoError(t, err)
	scope, err := access.NewWebKnowledgeReadScope(ctx, ws,
		[]*types.KnowledgeBase{lookup.kb}, lookup, nil)
	require.NoError(t, err)
	ctx, err = scope.Context(ctx)
	require.NoError(t, err)
	return ctx, scope
}

type strictToolLookup struct {
	user *types.User
	kb   *types.KnowledgeBase
	kbs  []*types.KnowledgeBase
}

func (l *strictToolLookup) GetUserByID(context.Context, string) (*types.User, error) {
	return l.user, nil
}

func (l *strictToolLookup) member(user string) *types.TenantMember {
	return &types.TenantMember{
		UserID: user, TenantID: 1, Role: types.TenantRoleViewer, Status: types.TenantMemberStatusActive,
	}
}

func (l *strictToolLookup) GetMembership(_ context.Context, user string, tenant uint64) (*types.TenantMember, error) {
	if tenant != 1 {
		return nil, nil
	}
	return l.member(user), nil
}

func (l *strictToolLookup) ListByUser(context.Context, string) ([]*types.TenantMember, error) {
	return []*types.TenantMember{l.member(l.user.ID)}, nil
}

func (l *strictToolLookup) GetTenantsByIDs(_ context.Context, ids []uint64) (map[uint64]*types.Tenant, error) {
	out := map[uint64]*types.Tenant{}
	for _, id := range ids {
		out[id] = &types.Tenant{ID: id, Status: "active"}
	}
	return out, nil
}

func (l *strictToolLookup) GetKnowledgeBaseByIDOnly(_ context.Context, id string) (*types.KnowledgeBase, error) {
	for _, kb := range l.kbs {
		if kb != nil && kb.ID == id {
			clone := *kb
			return &clone, nil
		}
	}
	if l.kb != nil {
		clone := *l.kb
		return &clone, nil
	}
	return nil, access.ErrNotFound
}

func TestStrictWebSearchClassifiesCoverageTimeoutDistinctly(t *testing.T) {
	t.Run("coverage timeout keeps fail-closed and timeout sentinel", func(t *testing.T) {
		ctx, scope := strictWebSearchToolContext(t)
		timeoutErr := access.NewWebKnowledgeCoverageTimeoutError(context.DeadlineExceeded)
		tool := NewSearchKnowledgeTool(
			&strictWebFailingKBService{err: timeoutErr}, nil, nil,
			types.SearchTargets{{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-1", TenantID: 1}},
			nil, &config.Config{Conversation: &config.ConversationConfig{}},
		)
		res, err := tool.Execute(ctx, json.RawMessage(`{"query":"q"}`))
		require.Error(t, err)
		require.ErrorIs(t, err, access.ErrWebKnowledgeCoverageTimeout)
		require.ErrorIs(t, err, access.ErrWebKnowledgeCoverageIncomplete)
		require.True(t, access.IsWebKnowledgeCoverageTimeout(err))
		require.NotNil(t, res)
		require.False(t, res.Success)
		require.Contains(t, res.Error, "timed out")
		// The coverage failure stays sticky and fail-closed.
		require.ErrorIs(t, scope.ValidateOutput(ctx), access.ErrWebKnowledgeCoverageTimeout)
		require.ErrorIs(t, scope.ValidateOutput(ctx), access.ErrWebKnowledgeCoverageIncomplete)
	})

	t.Run("non-timeout coverage failure keeps authorization classification", func(t *testing.T) {
		ctx, scope := strictWebSearchToolContext(t)
		aclErr := errors.New("vector store unavailable")
		tool := NewSearchKnowledgeTool(
			&strictWebFailingKBService{err: aclErr}, nil, nil,
			types.SearchTargets{{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-1", TenantID: 1}},
			nil, &config.Config{Conversation: &config.ConversationConfig{}},
		)
		res, err := tool.Execute(ctx, json.RawMessage(`{"query":"q"}`))
		require.Error(t, err)
		require.ErrorIs(t, err, access.ErrWebKnowledgeCoverageIncomplete)
		require.False(t, access.IsWebKnowledgeCoverageTimeout(err))
		require.NotErrorIs(t, err, access.ErrWebKnowledgeCoverageTimeout)
		require.NotNil(t, res)
		require.False(t, res.Success)
		require.ErrorIs(t, scope.ValidateOutput(ctx), access.ErrWebKnowledgeCoverageIncomplete)
		require.False(t, access.IsWebKnowledgeCoverageTimeout(scope.ValidateOutput(ctx)))
	})
}

// strictWebGroupErrorKBService returns one error per embedding model group so
// the cross-group precedence rule can be tested without a live store.
type strictWebGroupErrorKBService struct {
	stubKnowledgeBaseService
	kbs       []*types.KnowledgeBase
	modelKeys map[string]string
	errByKB   map[string]error
}

func (s *strictWebGroupErrorKBService) GetKnowledgeBasesByIDsOnly(
	context.Context, []string,
) ([]*types.KnowledgeBase, error) {
	return s.kbs, nil
}

func (s *strictWebGroupErrorKBService) ResolveEmbeddingModelKeys(
	context.Context, []*types.KnowledgeBase,
) map[string]string {
	return s.modelKeys
}

func (s *strictWebGroupErrorKBService) GetQueryEmbedding(
	_ context.Context, _ string, _ string,
) ([]float32, error) {
	// The embedding succeeds; each KB's HybridSearch returns its own group
	// error so both model groups report through concurrentSearchByTargets.
	return []float32{1, 2, 3}, nil
}

func (s *strictWebGroupErrorKBService) HybridSearch(
	_ context.Context, id string, _ types.SearchParams,
) ([]*types.SearchResult, error) {
	if err := s.errByKB[id]; err != nil {
		return nil, err
	}
	return nil, nil
}

func strictWebTwoKBService(t *testing.T, firstErr, secondErr error) (
	context.Context, *access.WebKnowledgeReadScope, *strictWebGroupErrorKBService,
) {
	t.Helper()
	u := &types.User{ID: "strict-user", IsActive: true}
	ctx := types.WithCaller(context.Background(), types.Caller{
		UserID: u.ID, TenantID: 1, Role: types.TenantRoleViewer,
	})
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: u.ID})
	ctx = types.WithExecutionTenant(ctx, 1)
	kbs := []*types.KnowledgeBase{
		{
			ID: "kb-1", TenantID: 1, Type: types.KnowledgeBaseTypeDocument,
			IndexingStrategy: types.IndexingStrategy{VectorEnabled: true, KeywordEnabled: true},
		},
		{
			ID: "kb-2", TenantID: 1, Type: types.KnowledgeBaseTypeDocument,
			IndexingStrategy: types.IndexingStrategy{VectorEnabled: true, KeywordEnabled: true},
		},
	}
	lookup := &strictToolLookup{user: u, kbs: kbs}
	ws, err := access.NewWebWorkspaceAccessResolver(lookup, lookup, lookup).Resolve(
		ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeCurrentWorkspace})
	require.NoError(t, err)
	ctx, err = ws.Context(ctx)
	require.NoError(t, err)
	scope, err := access.NewWebKnowledgeReadScope(ctx, ws, kbs, lookup, nil)
	require.NoError(t, err)
	ctx, err = scope.Context(ctx)
	require.NoError(t, err)
	svc := &strictWebGroupErrorKBService{
		kbs:       kbs,
		modelKeys: map[string]string{"kb-1": "group-1", "kb-2": "group-2"},
		errByKB:   map[string]error{"kb-1": firstErr, "kb-2": secondErr},
	}
	return ctx, scope, svc
}

func TestStrictWebSearchTimeoutDoesNotMaskAnotherGroupDenial(t *testing.T) {
	for _, tc := range []struct {
		name      string
		firstErr  error
		secondErr error
	}{
		{
			name:      "group1 timeout then group2 forbidden",
			firstErr:  access.NewWebKnowledgeCoverageTimeoutError(context.DeadlineExceeded),
			secondErr: access.ErrForbidden,
		},
		{
			name:      "group1 forbidden then group2 timeout",
			firstErr:  access.ErrForbidden,
			secondErr: access.NewWebKnowledgeCoverageTimeoutError(context.DeadlineExceeded),
		},
		{
			name:      "group1 timeout then group2 non-timeout incomplete coverage",
			firstErr:  access.NewWebKnowledgeCoverageTimeoutError(context.DeadlineExceeded),
			secondErr: access.ErrWebKnowledgeCoverageIncomplete,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, scope, svc := strictWebTwoKBService(t, tc.firstErr, tc.secondErr)
			// Use a single multi-model group decision: force both targets into
			// the same HybridSearch call set by disabling keyword-only shortcuts
			// is unnecessary; the per-group errors are exercised through
			// concurrentSearchByTargets.
			tool := NewSearchKnowledgeTool(
				svc, nil, nil,
				types.SearchTargets{
					{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-1", TenantID: 1},
					{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-2", TenantID: 1},
				},
				nil, &config.Config{Conversation: &config.ConversationConfig{}},
			)
			res, err := tool.Execute(ctx, json.RawMessage(`{"query":"q"}`))
			require.Error(t, err)
			require.ErrorIs(t, err, access.ErrWebKnowledgeCoverageIncomplete)
			require.False(t, access.IsWebKnowledgeCoverageTimeout(err),
				"non-timeout failure must win over timeout: %v", err)
			require.NotErrorIs(t, err, access.ErrWebKnowledgeCoverageTimeout)
			require.NotNil(t, res)
			require.False(t, res.Success)
			// Scope stays fail-closed with the authorization/coverage cause.
			outErr := scope.ValidateOutput(ctx)
			require.ErrorIs(t, outErr, access.ErrWebKnowledgeCoverageIncomplete)
			require.False(t, access.IsWebKnowledgeCoverageTimeout(outErr))
		})
	}
}

func TestStrictWebSearchAllGroupTimeoutsStillReportCoverageTimeout(t *testing.T) {
	ctx, scope, svc := strictWebTwoKBService(t,
		access.NewWebKnowledgeCoverageTimeoutError(context.DeadlineExceeded),
		access.NewWebKnowledgeCoverageTimeoutError(context.DeadlineExceeded))
	tool := NewSearchKnowledgeTool(
		svc, nil, nil,
		types.SearchTargets{
			{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-1", TenantID: 1},
			{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-2", TenantID: 1},
		},
		nil, &config.Config{Conversation: &config.ConversationConfig{}},
	)
	res, err := tool.Execute(ctx, json.RawMessage(`{"query":"q"}`))
	require.Error(t, err)
	require.True(t, access.IsWebKnowledgeCoverageTimeout(err))
	require.ErrorIs(t, err, access.ErrWebKnowledgeCoverageIncomplete)
	require.NotNil(t, res)
	require.False(t, res.Success)
	require.True(t, access.IsWebKnowledgeCoverageTimeout(scope.ValidateOutput(ctx)))
}
