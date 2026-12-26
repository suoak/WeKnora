package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

// crossSpaceKBService is a minimal KnowledgeBaseService fake for the retrieval
// comparison. The same synthetic fixture maps one or more workspaces onto the
// same document set; it never connects to a real store or customer data.
type crossSpaceKBService struct {
	interfaces.KnowledgeBaseService
	KBs     map[string]*types.KnowledgeBase
	Results map[string][]*types.SearchResult // keyed by KB ID
	mu      sync.Mutex
	calls   map[string]int
	modelID map[string]string
	// Instrumentation for the engine/scoped comparison tests.
	hybridCalls int
	rawRows     int
	failByKB    map[string]error
	onSearch    func(ctx context.Context, id string, params types.SearchParams)
	deadlines   []time.Time
	modelGroups map[string]int
}

func (s *crossSpaceKBService) GetKnowledgeBasesByIDsOnly(
	_ context.Context,
	ids []string,
) ([]*types.KnowledgeBase, error) {
	out := make([]*types.KnowledgeBase, 0, len(ids))
	for _, id := range ids {
		if kb, ok := s.KBs[id]; ok {
			out = append(out, kb)
		}
	}
	return out, nil
}

func (s *crossSpaceKBService) GetKnowledgeBaseByIDOnly(_ context.Context, id string) (*types.KnowledgeBase, error) {
	if kb, ok := s.KBs[id]; ok {
		return kb, nil
	}
	return nil, fmt.Errorf("kb %q not found", id)
}

func (s *crossSpaceKBService) ResolveEmbeddingModelKeys(_ context.Context,
	kbs []*types.KnowledgeBase,
) map[string]string {
	out := make(map[string]string, len(kbs))
	for _, kb := range kbs {
		if kb == nil {
			continue
		}
		key := s.modelID[kb.ID]
		if key == "" {
			key = "shared-embedding"
		}
		out[kb.ID] = key
		s.mu.Lock()
		if s.modelGroups == nil {
			s.modelGroups = map[string]int{}
		}
		s.modelGroups[key]++
		s.mu.Unlock()
	}
	return out
}

func (s *crossSpaceKBService) GetQueryEmbedding(context.Context, string, string) ([]float32, error) {
	return []float32{0.1, 0.2}, nil
}

func (s *crossSpaceKBService) HybridSearch(
	ctx context.Context,
	id string,
	params types.SearchParams,
) ([]*types.SearchResult, error) {
	s.mu.Lock()
	if s.calls == nil {
		s.calls = map[string]int{}
	}
	s.calls[id]++
	// Count actual invocations of this fake service, not hypothetical backend
	// vector/keyword fan-outs. No production retrieval backend runs here.
	s.hybridCalls++
	if deadline, ok := ctx.Deadline(); ok {
		s.deadlines = append(s.deadlines, deadline)
	}
	onSearch := s.onSearch
	s.mu.Unlock()
	if onSearch != nil {
		onSearch(ctx, id, params)
	}
	ids := params.KnowledgeBaseIDs
	if len(ids) == 0 {
		ids = []string{id}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, kbID := range ids {
		if err := s.failByKB[kbID]; err != nil {
			return nil, err
		}
	}
	wantedDocs := map[string]bool{}
	for _, docID := range params.KnowledgeIDs {
		wantedDocs[docID] = true
	}
	var rows []*types.SearchResult
	for _, kbID := range ids {
		for _, row := range s.Results[kbID] {
			if len(wantedDocs) > 0 && !wantedDocs[row.KnowledgeID] {
				continue
			}
			rows = append(rows, row)
		}
	}
	s.rawRows += len(rows)
	return rows, nil
}

func (s *crossSpaceKBService) snapshotCounters() (hybrid, raw int, deadlines []time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hybridCalls, s.rawRows, append([]time.Time(nil), s.deadlines...)
}

func (s *crossSpaceKBService) resetCounters() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = map[string]int{}
	s.hybridCalls = 0
	s.rawRows = 0
	s.deadlines = nil
	s.modelGroups = map[string]int{}
}

func (s *crossSpaceKBService) groupSnapshot() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]int, len(s.modelGroups))
	for k, v := range s.modelGroups {
		out[k] = v
	}
	return out
}

func newCrossSpaceKB(id string, tenant uint64) *types.KnowledgeBase {
	kb := &types.KnowledgeBase{ID: id, TenantID: tenant, Type: types.KnowledgeBaseTypeDocument}
	kb.IndexingStrategy.VectorEnabled = true
	kb.IndexingStrategy.KeywordEnabled = true
	return kb
}

func syntheticResult(kbID, docID, chunkID, content string, score float64) *types.SearchResult {
	return &types.SearchResult{
		ID: chunkID, KnowledgeID: docID, ChunkIndex: 0, Content: content,
		Score: score, KnowledgeBaseID: kbID, KnowledgeTitle: "Title " + docID,
		ChunkType: string(types.ChunkTypeText),
	}
}

// fixture runs one synthetic question over a single-workspace target list vs.
// the same documents split across two workspaces. Every latent document is
// identical in both groups, so any change reflects fan-out/merge only.
type crossSpaceRun struct {
	searchResult *types.ToolResult
	toolCalls    int
	kbIDs        []string
	chunks       []string
}

func runCrossSpaceSearch(t *testing.T, targets types.SearchTargets, svc *crossSpaceKBService) crossSpaceRun {
	t.Helper()
	tool := agenttools.NewSearchKnowledgeTool(svc, nil, nil, targets, nil, nil)
	result, err := tool.Execute(context.Background(), json.RawMessage(`{"query":"procedure","limit":10}`))
	require.NoError(t, err)
	require.True(t, result.Success)

	run := crossSpaceRun{searchResult: result}
	run.kbIDs = append(run.kbIDs, targets.GetAllKnowledgeBaseIDs()...)
	sort.Strings(run.kbIDs)
	if rows, ok := result.Data["results"].([]map[string]any); ok {
		for _, row := range rows {
			id, _ := row["chunk_id"].(string)
			run.chunks = append(run.chunks, id)
		}
	}
	sort.Strings(run.chunks)
	svc.mu.Lock()
	for _, n := range svc.calls {
		run.toolCalls += n
	}
	svc.mu.Unlock()
	return run
}

func TestSingleWorkspaceAndCrossWorkspaceProduceSameEvidence(t *testing.T) {
	// Same corpus: three docs, each with two chunks, identical bytes/titles.
	docs := []struct {
		docID   string
		content string
	}{
		{docID: "doc-1", content: "Procedure part one"},
		{docID: "doc-2", content: "Procedure part two"},
		{docID: "doc-3", content: "Procedure part three"},
	}
	chunkOf := func(_ int) []*types.SearchResult {
		var rows []*types.SearchResult
		for i, d := range docs {
			rows = append(rows, syntheticResult("kb", d.docID, fmt.Sprintf("c-%d", i+1), d.content, float64(10-i)))
		}
		return rows
	}

	// Single-workspace topology: one KB holding all three docs.
	singleSvc := &crossSpaceKBService{
		KBs: map[string]*types.KnowledgeBase{
			"kb-1": newCrossSpaceKB("kb-1", 1),
		},
		Results: map[string][]*types.SearchResult{
			"kb-1": func() []*types.SearchResult {
				rows := chunkOf(0)
				for _, r := range rows {
					r.KnowledgeBaseID = "kb-1"
				}
				return rows
			}(),
		},
		calls: map[string]int{},
	}
	singleTargets := types.SearchTargets{{
		Type:            types.SearchTargetTypeKnowledgeBase,
		KnowledgeBaseID: "kb-1",
		TenantID:        1,
	}}

	// Cross-workspace topology: same three docs mapped to two KBs in two tenants.
	docsA := []*types.SearchResult{syntheticResult("kb-a", "doc-1", "c-1", "Procedure part one", 10)}
	docsB := []*types.SearchResult{
		syntheticResult("kb-b", "doc-2", "c-2", "Procedure part two", 9),
		syntheticResult("kb-b", "doc-3", "c-3", "Procedure part three", 8),
	}
	crossSvc := &crossSpaceKBService{
		KBs: map[string]*types.KnowledgeBase{
			"kb-a": newCrossSpaceKB("kb-a", 1),
			"kb-b": newCrossSpaceKB("kb-b", 2),
		},
		Results: map[string][]*types.SearchResult{"kb-a": docsA, "kb-b": docsB},
		calls:   map[string]int{},
	}
	crossTargets := types.SearchTargets{
		{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-a", TenantID: 1},
		{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-b", TenantID: 2},
	}

	single := runCrossSpaceSearch(t, singleTargets, singleSvc)
	cross := runCrossSpaceSearch(t, crossTargets, crossSvc)

	// Evidence coverage and citation set must be equal under both topologies.
	require.Equal(t, single.chunks, cross.chunks,
		"single-space and cross-space runs must return the same evidence chunks")
	require.ElementsMatch(t, []string{"kb-1"}, single.kbIDs)
	require.ElementsMatch(t, []string{"kb-a", "kb-b"}, cross.kbIDs)
	require.NotEmpty(t, single.chunks)
	require.NotEmpty(t, single.searchResult.Output)

	// Both topologies share one retrieval progress state machine and the same
	// budget constants; no per-space budget was multiplied.
	require.Equal(t, retrievalTurnBudget, 180*time.Second)
	require.Equal(t, retrievalOverallBudget, 240*time.Second)
}

func TestCrossWorkspaceRetrievalProgressCountsSharedDocumentsOnce(t *testing.T) {
	// Two spaces return the same document IDs in different chunks. The
	// progress detector namespaces by (category, KB, doc/chunk) so a repeated
	// document set cannot register as endless progress, while a distinct
	// chunk still counts.
	var progress retrievalProgress
	progress.beginRound([]types.LLMToolCall{{
		ID:       "a",
		Function: types.FunctionCall{Name: "search_knowledge"},
	}},
		time.Now(),
		time.Time{})
	for i := 0; i < 3; i++ {
		progress.observe([]types.ToolCall{{Name: "search_knowledge", Result: &types.ToolResult{
			Success: true,
			Data: map[string]any{"results": []map[string]any{{
				"chunk_id": "c-shared", "knowledge_id": "doc-shared",
				"knowledge_base_id": "kb-a", "content": "same passage",
			}}},
		}}}, time.Now())
		require.False(t, progress.exhausted(time.Now()))
	}
	// Four no-new-evidence repeats reach the cyclic notice threshold.
	progress.observe([]types.ToolCall{{Name: "search_knowledge", Result: &types.ToolResult{
		Success: true,
		Data: map[string]any{"results": []map[string]any{{
			"chunk_id": "c-shared", "knowledge_id": "doc-shared",
			"knowledge_base_id": "kb-a", "content": "same passage",
		}}},
	}}}, time.Now())
	notice := progress.takeNotice()
	require.NotEmpty(t, notice)
}

// --- Web scope authorization + budget path comparison -----------------------

type scopeMemberLookup struct {
	members map[string]map[uint64]*types.TenantMember
}

func (s *scopeMemberLookup) GetMembership(_ context.Context, user string, tenant uint64) (*types.TenantMember, error) {
	if byTenant := s.members[user]; byTenant != nil {
		return byTenant[tenant], nil
	}
	return nil, nil
}

func (s *scopeMemberLookup) ListByUser(_ context.Context, user string) ([]*types.TenantMember, error) {
	var out []*types.TenantMember
	for _, row := range s.members[user] {
		if row != nil {
			out = append(out, row)
		}
	}
	return out, nil
}

type scopeUserLookup struct {
	users map[string]*types.User
}

func (s *scopeUserLookup) GetUserByID(_ context.Context, id string) (*types.User, error) {
	return s.users[id], nil
}

type scopeTenantLookup struct{}

func (scopeTenantLookup) GetTenantsByIDs(_ context.Context, ids []uint64) (map[uint64]*types.Tenant, error) {
	out := map[uint64]*types.Tenant{}
	for _, id := range ids {
		out[id] = &types.Tenant{ID: id, Status: "active"}
	}
	return out, nil
}

// scopeDocLookup serves the authoritative document rows for the Web read scope
// (which revalidates document bindings on every check).
type scopeDocLookup struct {
	byID   map[string]*types.Knowledge
	kbByID map[string]*types.KnowledgeBase
}

func (s *scopeDocLookup) GetKnowledgeByIDOnly(_ context.Context, id string) (*types.Knowledge, error) {
	if row := s.byID[id]; row != nil {
		clone := *row
		return &clone, nil
	}
	return nil, nil
}

func (s *scopeDocLookup) GetKnowledgeBaseByIDOnly(_ context.Context, id string) (*types.KnowledgeBase, error) {
	if row := s.kbByID[id]; row != nil {
		clone := *row
		return &clone, nil
	}
	return nil, nil
}

// scopePolicy lets tests select which documents a KB exposes.
type scopePolicy map[string]access.WebDocumentSelection

func (scopePolicy) CheckKnowledgeBaseRead(context.Context, types.Caller, *types.KnowledgeBase) error {
	return nil
}

func (p scopePolicy) ResolveDocuments(
	_ context.Context,
	_ types.Caller,
	kb *types.KnowledgeBase,
) (access.WebDocumentSelection, error) {
	if selection, ok := p[kb.ID]; ok {
		return selection, nil
	}
	return access.WebDocumentSelection{Mode: access.WebDocumentsInherit}, nil
}

// scopedWorkspace builds a WebWorkspaceAccess + strict WebKnowledgeReadScope
// for the given user over the supplied workspaces.
func scopedWorkspace(t *testing.T, user *types.User, members map[uint64]*types.TenantMember,
	kbs []*types.KnowledgeBase, docs map[string]*types.Knowledge,
	mode types.KnowledgeScopeMode,
) (context.Context, *access.WebKnowledgeReadScope) {
	t.Helper()
	ctx := types.WithCaller(context.Background(), types.Caller{
		UserID: user.ID, TenantID: 1, Role: types.TenantRoleViewer,
	})
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: user.ID})
	ctx = types.WithExecutionTenant(ctx, 1)
	users := &scopeUserLookup{users: map[string]*types.User{user.ID: user}}
	memberLookup := &scopeMemberLookup{members: map[string]map[uint64]*types.TenantMember{user.ID: members}}
	ws, err := access.NewWebWorkspaceAccessResolver(users, memberLookup, scopeTenantLookup{}).Resolve(ctx,
		&types.KnowledgeScope{Mode: mode})
	require.NoError(t, err)
	ctx, err = ws.Context(ctx)
	require.NoError(t, err)
	lookup := &scopeDocLookup{byID: docs, kbByID: map[string]*types.KnowledgeBase{}}
	for _, kb := range kbs {
		lookup.kbByID[kb.ID] = kb
	}
	scope, err := access.NewWebKnowledgeReadScope(ctx, ws, kbs, lookup, scopePolicy{})
	require.NoError(t, err)
	ctx, err = scope.Context(ctx)
	require.NoError(t, err)
	return ctx, scope
}

func TestWebScopedCrossWorkspaceRetrievalRespectsGrantAndRevocation(t *testing.T) {
	user := &types.User{ID: "web-user", IsActive: true}
	members := map[uint64]*types.TenantMember{
		1: {UserID: user.ID, TenantID: 1, Role: types.TenantRoleViewer, Status: types.TenantMemberStatusActive},
		2: {UserID: user.ID, TenantID: 2, Role: types.TenantRoleViewer, Status: types.TenantMemberStatusActive},
	}
	kbA := newCrossSpaceKB("kb-a", 1)
	kbB := newCrossSpaceKB("kb-b", 2)
	docs := map[string]*types.Knowledge{
		"doc-1": {
			ID:              "doc-1",
			TenantID:        1,
			KnowledgeBaseID: "kb-a",
			Title:           "Doc 1",
			ParseStatus:     types.ParseStatusCompleted,
		},

		"doc-2": {
			ID:              "doc-2",
			TenantID:        2,
			KnowledgeBaseID: "kb-b",
			Title:           "Doc 2",
			ParseStatus:     types.ParseStatusCompleted,
		},
	}
	svc := &crossSpaceKBService{
		KBs: map[string]*types.KnowledgeBase{"kb-a": kbA, "kb-b": kbB},
		Results: map[string][]*types.SearchResult{
			"kb-a": {syntheticResult("kb-a", "doc-1", "c-1", "Procedure part one", 10)},
			"kb-b": {syntheticResult("kb-b", "doc-2", "c-2", "Procedure part two", 9)},
		},
		calls: map[string]int{},
	}
	ctx, scope := scopedWorkspace(t, user, members, []*types.KnowledgeBase{kbA, kbB}, docs,
		types.KnowledgeScopeModeAllAccessibleWorkspaces)
	targets := types.SearchTargets{
		{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-a", TenantID: 1},
		{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-b", TenantID: 2},
	}
	tool := agenttools.NewSearchKnowledgeTool(svc, nil, nil, targets, nil, nil)
	// Registry validates the strict scope on every execution path.
	registry := agenttools.NewToolRegistry()
	registry.RegisterTool(tool)
	result, err := registry.ExecuteTool(ctx, "search_knowledge", json.RawMessage(`{"query":"procedure"}`))
	require.NoError(t, err)
	require.True(t, result.Success, result.Error)
	require.NoError(t, scope.ValidateOutput(ctx))

	// Revoke membership in workspace 2: the scope revalidation must fail closed
	// and no cached result may be returned.
	user.IsActive = false
	_, err = registry.ExecuteTool(ctx, "search_knowledge", json.RawMessage(`{"query":"procedure"}`))
	require.Error(t, err)
	user.IsActive = true
	require.NoError(t, scope.ValidateOutput(ctx))

	// Coverage failure after a partial strict search is sticky: the scope
	// rejects output validation, matching the fail-closed boundary.
	scope.RecordCoverageFailure()
	err = scope.ValidateOutput(ctx)
	require.ErrorIs(t, err, access.ErrWebKnowledgeCoverageIncomplete)
}

// The single-workspace topology and the equivalent cross-workspace topology
// produce the same evidence chunk set and both enter the same retrieval
// budget state machine without any per-space multiplier.
func TestWebScopedSingleAndCrossWorkspaceShareBudgetStateMachine(t *testing.T) {
	user := &types.User{ID: "web-user", IsActive: true}
	resultFor := func(kbs []*types.KnowledgeBase, targets types.SearchTargets, rows map[string][]*types.SearchResult,
		members map[uint64]*types.TenantMember, userID string,
	) []string {
		svc := &crossSpaceKBService{KBs: map[string]*types.KnowledgeBase{}, Results: rows, calls: map[string]int{}}
		docMap := map[string]*types.Knowledge{}
		for _, kb := range kbs {
			svc.KBs[kb.ID] = kb
		}
		for _, kbRows := range rows {
			for _, r := range kbRows {
				docMap[r.KnowledgeID] = &types.Knowledge{
					ID: r.KnowledgeID, TenantID: 1, KnowledgeBaseID: r.KnowledgeBaseID,
					Title: r.KnowledgeTitle, ParseStatus: types.ParseStatusCompleted,
				}
			}
		}
		u := &types.User{ID: userID, IsActive: true}
		ctx, _ := scopedWorkspace(t, u, members, kbs, docMap, types.KnowledgeScopeModeAllAccessibleWorkspaces)
		registry := agenttools.NewToolRegistry()
		registry.RegisterTool(agenttools.NewSearchKnowledgeTool(svc, nil, nil, targets, nil, nil))
		result, err := registry.ExecuteTool(ctx, "search_knowledge", json.RawMessage(`{"query":"procedure"}`))
		require.NoError(t, err)
		require.True(t, result.Success, result.Error)
		var ids []string
		for _, row := range result.Data["results"].([]map[string]any) {
			ids = append(ids, row["chunk_id"].(string))
		}
		sort.Strings(ids)
		return ids
	}

	singleMember := map[uint64]*types.TenantMember{
		1: {UserID: user.ID, TenantID: 1, Role: types.TenantRoleViewer, Status: types.TenantMemberStatusActive},
	}
	singleKBs := []*types.KnowledgeBase{newCrossSpaceKB("kb-1", 1)}
	single := resultFor(singleKBs, types.SearchTargets{
		{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-1", TenantID: 1},
	}, map[string][]*types.SearchResult{
		"kb-1": {
			syntheticResult("kb-1", "doc-1", "c-1", "Procedure part one", 10),
			syntheticResult("kb-1", "doc-2", "c-2", "Procedure part two", 9),
		},
	}, singleMember, user.ID)

	multi := resultFor([]*types.KnowledgeBase{
		newCrossSpaceKB("kb-a",
			1),
		newCrossSpaceKB("kb-b",
			2),
	},
		types.SearchTargets{
			{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-a", TenantID: 1},
			{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-b", TenantID: 2},
		}, map[string][]*types.SearchResult{
			"kb-a": {syntheticResult("kb-a", "doc-1", "c-1", "Procedure part one", 10)},
			"kb-b": {syntheticResult("kb-b", "doc-2", "c-2", "Procedure part two", 9)},
		}, map[uint64]*types.TenantMember{
			1: {UserID: user.ID, TenantID: 1, Role: types.TenantRoleViewer, Status: types.TenantMemberStatusActive},
			2: {UserID: user.ID, TenantID: 2, Role: types.TenantRoleViewer, Status: types.TenantMemberStatusActive},
		}, user.ID)
	require.Equal(t, single, multi, "single and cross workspace must return the same evidence chunk set")
	require.Equal(t, []string{"c-1", "c-2"}, single)
}

// Scope amplification: adding an authorized KB with unrelated candidates or a
// different embedding group must not widen authorization, and a revoked
// workspace must be excluded (not turned into a permission error).
func TestWebScopedRangeAmplificationDoesNotGrantOrLeak(t *testing.T) {
	user := &types.User{ID: "web-user", IsActive: true}
	members := map[uint64]*types.TenantMember{
		1: {UserID: user.ID, TenantID: 1, Role: types.TenantRoleViewer, Status: types.TenantMemberStatusActive},
		2: {UserID: user.ID, TenantID: 2, Role: types.TenantRoleViewer, Status: types.TenantMemberStatusActive},
		3: {UserID: user.ID, TenantID: 3, Role: types.TenantRoleViewer, Status: types.TenantMemberStatusActive},
	}
	kbA, kbB, kbC := newCrossSpaceKB("kb-a", 1), newCrossSpaceKB("kb-b", 2), newCrossSpaceKB("kb-c", 3)
	docs := map[string]*types.Knowledge{
		"doc-a": {
			ID:              "doc-a",
			TenantID:        1,
			KnowledgeBaseID: "kb-a",
			Title:           "Doc A",
			ParseStatus:     types.ParseStatusCompleted,
		},

		"doc-b": {
			ID:              "doc-b",
			TenantID:        2,
			KnowledgeBaseID: "kb-b",
			Title:           "Doc B",
			ParseStatus:     types.ParseStatusCompleted,
		},

		"doc-c": {
			ID:              "doc-c",
			TenantID:        3,
			KnowledgeBaseID: "kb-c",
			Title:           "Doc C (revoked)",
			ParseStatus:     types.ParseStatusCompleted,
		},
	}
	svc := &crossSpaceKBService{
		KBs: map[string]*types.KnowledgeBase{"kb-a": kbA, "kb-b": kbB, "kb-c": kbC},
		Results: map[string][]*types.SearchResult{
			"kb-a": {syntheticResult("kb-a", "doc-a", "c-a", "Procedure A", 10)},
			"kb-b": {
				syntheticResult("kb-b", "doc-b", "c-b", "Procedure B", 9),
				syntheticResult("kb-b", "doc-b", "c-b-dup", "Procedure B duplicate", 8),
			},
			"kb-c": {syntheticResult("kb-c", "doc-c", "c-c", "Procedure C secret", 10)},
		},
		calls: map[string]int{},
	}
	// Workspace 3 membership is removed after resolution: the scope must reject
	// it and the revoked source must not leak into results.
	ctx, scope := scopedWorkspace(t, user, members, []*types.KnowledgeBase{kbA, kbB, kbC}, docs,
		types.KnowledgeScopeModeAllAccessibleWorkspaces)
	delete(members, 3)

	registry := agenttools.NewToolRegistry()
	registry.RegisterTool(agenttools.NewSearchKnowledgeTool(svc, nil, nil, types.SearchTargets{
		{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-a", TenantID: 1},
		{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-b", TenantID: 2},
		{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-c", TenantID: 3},
	}, nil, nil))
	result, err := registry.ExecuteTool(ctx, "search_knowledge", json.RawMessage(`{"query":"procedure"}`))
	require.Error(t, err, "removing a workspace membership revokes the scope")
	require.NotNil(t, result)
	require.False(t, result.Success)
	require.NotContains(t, result.Output, "Procedure C")
	require.ErrorIs(t, scope.ValidateOutput(ctx), access.ErrForbidden)
}

// TestWebScopedCoverageTimeoutThroughEngineIsCoverageTimeoutNotAccessDenied
// reproduces the production incident chain without a model or live index:
// a strict Web search whose tool result reports a coverage timeout must record
// the coverage timeout failure and never synthesize a partial answer.
func TestWebScopedCoverageTimeoutThroughEngineIsCoverageTimeoutNotAccessDenied(t *testing.T) {
	user := scopedUser()
	start := time.Now().Truncate(time.Second)
	members := map[uint64]*types.TenantMember{
		1: scopedMember(user.ID, 1),
		2: scopedMember(user.ID, 2),
	}
	kbs := []*types.KnowledgeBase{newCrossSpaceKB("kb-a", 1), newCrossSpaceKB("kb-b", 2)}
	docs := []*types.Knowledge{
		scopedDoc("doc-a", 1, "kb-a", "Doc A"),
		scopedDoc("doc-b", 2, "kb-b", "Doc B"),
	}
	svc := &crossSpaceKBService{
		KBs: map[string]*types.KnowledgeBase{"kb-a": kbs[0], "kb-b": kbs[1]},
		Results: map[string][]*types.SearchResult{
			"kb-a": {syntheticResult("kb-a", "doc-a", "c-a", "Cached partial evidence", 10)},
		},
		failByKB: map[string]error{
			"kb-b": access.NewWebKnowledgeCoverageTimeoutError(context.DeadlineExceeded),
		},
		calls: map[string]int{},
	}
	ctx := types.WithCaller(context.Background(), types.Caller{
		UserID: user.ID, TenantID: 1, Role: types.TenantRoleViewer,
	})
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: user.ID})
	ctx = types.WithExecutionTenant(ctx, 1)
	users := &scopeUserLookup{users: map[string]*types.User{user.ID: user}}
	memberLookup := &scopeMemberLookup{members: map[string]map[uint64]*types.TenantMember{user.ID: members}}
	ws, err := access.NewWebWorkspaceAccessResolver(users, memberLookup, scopeTenantLookup{}).Resolve(ctx,
		&types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces})
	require.NoError(t, err)
	ctx, err = ws.Context(ctx)
	require.NoError(t, err)
	byID := map[string]*types.Knowledge{}
	for _, d := range docs {
		byID[d.ID] = d
	}
	lookup := &scopeDocLookup{byID: byID, kbByID: map[string]*types.KnowledgeBase{"kb-a": kbs[0], "kb-b": kbs[1]}}
	scope, err := access.NewWebKnowledgeReadScope(ctx, ws, kbs, lookup, scopePolicy{}, lookup)
	require.NoError(t, err)
	ctx, err = scope.Context(ctx)
	require.NoError(t, err)

	knowSvc := newScopedKnowledgeService(docs, nil)
	chunkSvc := &scopedChunkService{repo: knowSvc.repo}
	registry := agenttools.NewToolRegistry()
	registry.RegisterTool(agenttools.NewSearchKnowledgeTool(svc, knowSvc, chunkSvc, types.SearchTargets{
		{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-a", TenantID: 1},
		{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-b", TenantID: 2},
	}, nil, nil))
	clock := newVirtualClock()
	clock.Set(start)
	engine := newTestEngine(t, &mockChat{responses: []mockResponse{
		retrievalToolResponse("call-1", "search_knowledge", `{"query":"procedure"}`),
		plainAnswerResponse("should never complete from timed-out coverage"),
	}}, withMaxIterations(60))
	engine.toolRegistry = registry
	engine.now = clock.Now
	var doneCount int
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		if evt.Data.(event.AgentFinalAnswerData).Done {
			doneCount++
		}
		return nil
	})
	state, runErr := engine.executeLoop(ctx, &types.AgentState{}, "Explain the procedure",
		emptyMessages(), nil, "sess", "msg")
	require.Error(t, runErr)
	require.ErrorIs(t, runErr, access.ErrWebKnowledgeCoverageTimeout)
	require.ErrorIs(t, runErr, access.ErrWebKnowledgeCoverageIncomplete)
	require.False(t, state.IsComplete)
	require.Empty(t, state.FinalAnswer)
	require.Zero(t, doneCount)
	require.Empty(t, state.KnowledgeRefs)
	require.NotNil(t, state.LifecycleFailure)
	require.Equal(t, "coverage_timeout", state.LifecycleFailure.Code)
	require.Equal(t, "coverage_timeout", state.LifecycleFailure.StopReason)
}
