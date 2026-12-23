package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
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

// scopedKnowledgeService is a synthetic in-memory KnowledgeService backing the
// real SearchKnowledgeTool/ListDocumentsTool inside the AgentEngine budget
// tests. It is not a production index or database.
type scopedKnowledgeService struct {
	interfaces.KnowledgeService
	mu         sync.Mutex
	docs       map[string]*types.Knowledge
	byKB       map[string][]*types.Knowledge
	chunks     map[string][]*types.Chunk
	repo       *scopedChunkRepository
	listOps    int
	readOwners map[string]uint64
}

func newScopedKnowledgeService(docs []*types.Knowledge, chunks map[string][]*types.Chunk) *scopedKnowledgeService {
	s := &scopedKnowledgeService{
		docs:       map[string]*types.Knowledge{},
		byKB:       map[string][]*types.Knowledge{},
		chunks:     chunks,
		readOwners: map[string]uint64{},
	}
	for _, d := range docs {
		clone := *d
		s.docs[d.ID] = &clone
		s.byKB[d.KnowledgeBaseID] = append(s.byKB[d.KnowledgeBaseID], d)
	}
	s.repo = &scopedChunkRepository{service: s}
	return s
}

func (s *scopedKnowledgeService) GetKnowledgeByIDOnly(_ context.Context, id string) (*types.Knowledge, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if row := s.docs[id]; row != nil {
		clone := *row
		return &clone, nil
	}
	return nil, nil
}

func (s *scopedKnowledgeService) ListPagedKnowledgeByKnowledgeBaseID(
	_ context.Context, kbID string, page *types.Pagination, _ types.KnowledgeListFilter,
) (*types.PageResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listOps++
	all := s.byKB[kbID]
	start, end := pageBounds(len(all), page)
	return &types.PageResult{Data: all[start:end], Total: int64(len(all))}, nil
}

func (s *scopedKnowledgeService) GetKnowledgeBatch(
	_ context.Context,
	_ uint64,
	ids []string,
) ([]*types.Knowledge, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*types.Knowledge
	for _, id := range ids {
		if row := s.docs[id]; row != nil {
			out = append(out, row)
		}
	}
	return out, nil
}

func pageBounds(total int, page *types.Pagination) (int, int) {
	size, number := 20, 1
	if page != nil && page.PageSize > 0 {
		size = page.PageSize
	}
	if page != nil && page.Page > 0 {
		number = page.Page
	}
	start := (number - 1) * size
	if start > total {
		start = total
	}
	end := start + size
	if end > total {
		end = total
	}
	return start, end
}

type scopedChunkRepository struct {
	interfaces.ChunkRepository
	service *scopedKnowledgeService
}

func (r *scopedChunkRepository) ListPagedChunksByKnowledgeID(
	ctx context.Context, tenant uint64, knowledgeID string, page *types.Pagination,
	_ []types.ChunkType, _ []string, _ string, _ string, _ string, _ string, _ *bool,
) ([]*types.Chunk, int64, error) {
	r.service.mu.Lock()
	defer r.service.mu.Unlock()
	doc := r.service.docs[knowledgeID]
	actualTenant, ok := types.TenantIDFromContext(ctx)
	// The argument is the document owner selected by the real tool; this fake
	// has no ExactPublishedReadContext receipt adapter. The context retains
	// the caller execution tenant, rather than pretending to be a real service.
	if doc == nil || tenant != doc.TenantID || !ok || actualTenant != 1 {
		return nil,
			0,
			fmt.Errorf("document %s chunk read owner mismatch: arg=%d context=%d",
				knowledgeID,
				tenant,
				actualTenant)
	}
	r.service.readOwners[knowledgeID] = tenant
	all := r.service.chunks[knowledgeID]
	start, end := pageBounds(len(all), page)
	return all[start:end], int64(len(all)), nil
}

func (r *scopedChunkRepository) ListChunksByParentIDs(_ context.Context, _ uint64, _ []string) ([]*types.Chunk, error) {
	return nil, nil
}

func (r *scopedChunkRepository) GetChunkByIDOnly(_ context.Context, id string) (*types.Chunk, error) {
	for _, rows := range r.service.chunks {
		for _, chunk := range rows {
			if chunk.ID == id {
				return chunk, nil
			}
		}
	}
	return nil, nil
}

type scopedChunkService struct {
	interfaces.ChunkService
	repo *scopedChunkRepository
}

func (s *scopedChunkService) GetChunkByIDOnly(ctx context.Context, id string) (*types.Chunk, error) {
	return s.repo.GetChunkByIDOnly(ctx, id)
}

func (s *scopedChunkService) GetRepository() interfaces.ChunkRepository { return s.repo }

type scopedEngineResult struct {
	state          *types.AgentState
	err            error
	doneCount      int
	answerText     string
	toolRows       int
	rawRows        int
	hybridCalls    int
	evidence       map[string]string
	readOwners     map[string]uint64
	deadlines      []time.Time
	searchCalls    int
	listCalls      int
	toolFailures   []string
	modelGroups    map[string]int
	evidenceRounds int
}

// runScopedEngine drives the real AgentEngine/Registry/SearchKnowledgeTool/
// ListDocumentsTool/ReadDocumentTool under a real strict WebKnowledgeReadScope.
func runScopedEngine(t *testing.T, user *types.User, members map[uint64]*types.TenantMember,
	kbs []*types.KnowledgeBase, docs []*types.Knowledge, svc *crossSpaceKBService,
	targets types.SearchTargets, policy scopePolicy, mode types.KnowledgeScopeMode,
	model *mockChat, start time.Time, configure ...func(*AgentEngine),
) scopedEngineResult {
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
	byID := map[string]*types.Knowledge{}
	for _, d := range docs {
		byID[d.ID] = d
	}
	kbByID := map[string]*types.KnowledgeBase{}
	for _, kb := range kbs {
		kbByID[kb.ID] = kb
	}
	for _, d := range docs {
		kb := kbByID[d.KnowledgeBaseID]
		require.NotNil(t, kb, "document %s must belong to a fixture KB", d.ID)
		require.Equal(t, kb.TenantID, d.TenantID, "document %s owner must match KB", d.ID)
	}
	lookup := &scopeDocLookup{byID: byID, kbByID: kbByID}
	scope, err := access.NewWebKnowledgeReadScope(ctx, ws, kbs, lookup, policy, lookup)
	require.NoError(t, err)
	ctx, err = scope.Context(ctx)
	require.NoError(t, err)
	if svc == nil {
		svc = &crossSpaceKBService{}
	}
	if svc.modelID == nil {
		svc.modelID = map[string]string{}
	}
	svc.resetCounters()
	knowSvc := newScopedKnowledgeService(docs, map[string][]*types.Chunk{})
	chunkSvc := &scopedChunkService{repo: knowSvc.repo}
	registry := agenttools.NewToolRegistry()
	registry.RegisterTool(agenttools.NewListDocumentsTool(knowSvc, targets))
	registry.RegisterTool(agenttools.NewSearchKnowledgeTool(svc, knowSvc, chunkSvc, targets, nil, nil))
	registry.RegisterTool(agenttools.NewReadDocumentTool(knowSvc, chunkSvc, targets))
	clock := newVirtualClock()
	clock.Set(start)
	engine := newTestEngine(t, model, withMaxIterations(60))
	engine.toolRegistry = registry
	engine.now = clock.Now
	engine.retrievalBudgets = retrievalBudgets{
		retrieve: 180 * time.Second, synthesis: 60 * time.Second, overall: 240 * time.Second,
	}
	for _, config := range configure {
		config(engine)
	}
	out := scopedEngineResult{evidence: map[string]string{}}
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		data := evt.Data.(event.AgentFinalAnswerData)
		if data.Done {
			out.doneCount++
		}
		return nil
	})
	engine.eventBus.On(event.EventAgentToolResult, func(_ context.Context, evt event.Event) error {
		data := evt.Data.(event.AgentToolResultData)
		if !data.Success {
			out.toolFailures = append(out.toolFailures, data.ToolName+": "+data.Error)
			return nil
		}
		if data.ToolName == "search_knowledge" ||
			data.ToolName == "read_document" ||
			data.ToolName == "list_documents" {
			out.evidenceRounds++
		}
		switch rows := data.Data["results"].(type) {
		case []map[string]any:
			out.toolRows += len(rows)
			for _, row := range rows {
				doc := byID[fmt.Sprint(row["knowledge_id"])]
				require.NotNil(t, doc, "returned evidence must resolve through scope document lookup")
				require.Equal(t, doc.KnowledgeBaseID, row["knowledge_base_id"])
				require.Equal(t, kbByID[doc.KnowledgeBaseID].TenantID, doc.TenantID)
				// Logical source/chunk identity and visible body are topology-independent.
				out.evidence[doc.ID+"/"+fmt.Sprint(row["chunk_id"])] = fmt.Sprint(row["knowledge_title"]) +
					"\n" +
					fmt.Sprint(row["content"])
			}

		case []interface{}:
			out.toolRows += len(rows)
		}
		switch docs := data.Data["documents"].(type) {
		case []map[string]any:
			out.toolRows += len(docs)
		case []interface{}:
			out.toolRows += len(docs)
		}
		return nil
	})
	state, runErr := engine.executeLoop(ctx, &types.AgentState{}, "Explain the procedure",
		emptyMessages(), nil, "sess", "msg")
	if len(model.responses) == 8 {
		require.Len(t, model.calls, 8)
		require.Equal(t,
			"none",
			model.opts[7].ToolChoice,
			"eighth physical LLM call must be the one tool-free synthesis")
	}
	out.state = state
	out.err = runErr
	if state != nil {
		out.answerText = state.FinalAnswer
	}
	out.hybridCalls, out.rawRows, out.deadlines = svc.snapshotCounters()
	out.modelGroups = svc.groupSnapshot()
	out.searchCalls = svc.calls["kb-a"] + svc.calls["kb-b"] + svc.calls["kb-c"] + svc.calls["kb-1"]
	knowSvc.mu.Lock()
	out.listCalls = knowSvc.listOps
	out.readOwners = knowSvc.readOwners
	knowSvc.mu.Unlock()
	return out
}

func (c *virtualClock) Set(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = now
}

func scopedUser() *types.User { return &types.User{ID: "web-user", IsActive: true} }

func scopedMember(userID string, tenant uint64) *types.TenantMember {
	return &types.TenantMember{
		UserID: userID, TenantID: tenant, Role: types.TenantRoleViewer,
		Status: types.TenantMemberStatusActive,
	}
}

func scopedDoc(id string, tenant uint64, kbID, title string) *types.Knowledge {
	return &types.Knowledge{
		ID: id, TenantID: tenant, KnowledgeBaseID: kbID, Title: title,
		ParseStatus: types.ParseStatusCompleted, EnableStatus: "enabled",
	}
}

func TestWebScopedSingleAndCrossWorkspaceEnterAgentEngineBudget(t *testing.T) {
	user := scopedUser()
	start := time.Now()
	docs := []*types.Knowledge{
		scopedDoc("doc-1", 1, "kb-a", "Title doc-1"),
		scopedDoc("doc-2", 2, "kb-b", "Title doc-2"),
	}
	require.Equal(t, uint64(1), docs[0].TenantID)
	require.Equal(t, uint64(2), docs[1].TenantID)

	singleSvc := &crossSpaceKBService{
		KBs: map[string]*types.KnowledgeBase{"kb-1": newCrossSpaceKB("kb-1", 1)},
		Results: map[string][]*types.SearchResult{
			"kb-1": {
				syntheticResult("kb-1", "doc-1", "c-1", "Procedure part one", 10),
				syntheticResult("kb-1", "doc-2", "c-2", "Procedure part two", 9),
			},
		},
		modelID: map[string]string{"kb-1": "embed-shared"},
		calls:   map[string]int{},
	}
	single := runScopedEngine(t, user,
		map[uint64]*types.TenantMember{1: scopedMember(user.ID, 1)},
		[]*types.KnowledgeBase{newCrossSpaceKB("kb-1", 1)},
		[]*types.Knowledge{scopedDoc("doc-1", 1, "kb-1", "Title doc-1"), scopedDoc("doc-2", 1, "kb-1", "Title doc-2")},
		singleSvc,
		types.SearchTargets{{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-1", TenantID: 1}},
		scopePolicy{}, types.KnowledgeScopeModeAllAccessibleWorkspaces,
		&mockChat{responses: scopedBudgetResponses()},
		start,
		func(e *AgentEngine) { e.retrievalBudgets.retrieve = 5 * time.Second })
	require.NoError(t, single.err)
	require.True(t, single.state.IsComplete)
	require.Contains(t, single.answerText, "procedure answer")
	require.Equal(t, 12, single.toolRows, "single-space search returns both evidence chunks")

	crossSvc := &crossSpaceKBService{
		KBs: map[string]*types.KnowledgeBase{"kb-a": newCrossSpaceKB("kb-a", 1), "kb-b": newCrossSpaceKB("kb-b", 2)},
		Results: map[string][]*types.SearchResult{
			"kb-a": {syntheticResult("kb-a", "doc-1", "c-1", "Procedure part one", 10)},
			"kb-b": {syntheticResult("kb-b", "doc-2", "c-2", "Procedure part two", 9)},
		},
		modelID: map[string]string{"kb-a": "embed-shared", "kb-b": "embed-shared"},
		calls:   map[string]int{},
	}
	cross := runScopedEngine(t, user,
		map[uint64]*types.TenantMember{1: scopedMember(user.ID, 1), 2: scopedMember(user.ID, 2)},
		[]*types.KnowledgeBase{newCrossSpaceKB("kb-a", 1), newCrossSpaceKB("kb-b", 2)},
		docs,
		crossSvc,
		types.SearchTargets{
			{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-a", TenantID: 1},
			{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-b", TenantID: 2},
		},
		scopePolicy{}, types.KnowledgeScopeModeAllAccessibleWorkspaces,
		&mockChat{responses: scopedBudgetResponses()},
		start,
		func(e *AgentEngine) { e.retrievalBudgets.retrieve = 5 * time.Second })
	require.NoError(t, cross.err)
	require.True(t, cross.state.IsComplete)
	require.Contains(t, cross.answerText, "procedure answer")
	require.Equal(t, 12, cross.toolRows, "cross-space search returns the same two evidence chunks")
	require.Equal(t, single.doneCount, cross.doneCount)
	require.Equal(t, 6, single.hybridCalls)
	require.Equal(t, 6, cross.hybridCalls)
	require.Equal(t, single.evidence, cross.evidence)
	require.Equal(t, map[string]uint64{"doc-1": 1, "doc-2": 1}, single.readOwners)
	require.Equal(t, map[string]uint64{"doc-1": 1, "doc-2": 2}, cross.readOwners)
	require.Equal(t,
		map[string]string{
			"doc-1/c-1": "Title doc-1\nProcedure part one",
			"doc-2/c-2": "Title doc-2\nProcedure part two",
		},
		single.evidence)
	for _, result := range []scopedEngineResult{single, cross} {
		require.Contains(t, result.answerText, `chunk_id="c-1"`)
		require.Contains(t, result.answerText, `chunk_id="c-2"`)
		require.NotContains(t, result.answerText, "<ref", "citations pass through production modelcontext decoding")
		require.Equal(t, 1, result.doneCount)
		require.Equal(t, 8, result.evidenceRounds, "two real document reads followed by six repeated search batches")
	}
	normalize := func(answer string) string {
		for _, id := range []string{"kb-1", "kb-a", "kb-b"} {
			answer = strings.ReplaceAll(answer, id, "logical-kb")
		}
		return answer
	}
	require.Equal(t, normalize(single.answerText), normalize(cross.answerText))
	require.Equal(t, single.rawRows, cross.rawRows)
	require.Equal(t, 6, single.searchCalls)
	require.Equal(t, 6, cross.searchCalls)
	require.Equal(t, single.evidenceRounds, cross.evidenceRounds)
	require.Equal(t, 6, single.modelGroups["embed-shared"])
	require.Equal(t, 12, cross.modelGroups["embed-shared"],
		"cross-space comparison resolves both spaces into the same embedding model group")
	require.Len(t, single.modelGroups, 1)
	require.Len(t, cross.modelGroups, 1)
	require.Len(t, single.deadlines, 6)
	require.Len(t, cross.deadlines, 6)
	// Five seconds is below the per-tool timeout, so the observations must
	// reflect the engine window, not the generic 60s tool ceiling.
	wantDeadline := start.Add(5 * time.Second)
	for _, result := range []scopedEngineResult{single, cross} {
		for _, deadline := range result.deadlines {
			require.WithinDuration(t, wantDeadline, deadline, time.Millisecond)
		}
	}
	require.Equal(t, single.deadlines, cross.deadlines, "one shared window regardless of workspace count")
}

func TestWebScopedRangeAmplificationKeepsAuthorizationAndBudget(t *testing.T) {
	user := scopedUser()
	start := time.Now().Truncate(time.Second)
	members := map[uint64]*types.TenantMember{
		1: scopedMember(user.ID, 1),
		2: scopedMember(user.ID, 2),
		3: scopedMember(user.ID, 3),
	}
	kbs := []*types.KnowledgeBase{
		newCrossSpaceKB("kb-a", 1), newCrossSpaceKB("kb-b", 2), newCrossSpaceKB("kb-c", 3),
	}
	docs := []*types.Knowledge{
		scopedDoc("doc-a", 1, "kb-a", "Doc A"),
		scopedDoc("doc-b", 2, "kb-b", "Doc B"),
		scopedDoc("doc-c", 3, "kb-c", "Doc C"),
		scopedDoc("doc-unrelated", 3, "kb-c", "Unrelated"),
	}
	svc := &crossSpaceKBService{
		KBs: map[string]*types.KnowledgeBase{"kb-a": kbs[0], "kb-b": kbs[1], "kb-c": kbs[2]},
		Results: map[string][]*types.SearchResult{
			"kb-a": {
				syntheticResult("kb-a", "doc-a", "c-a", "Shared evidence passage", 10),
				syntheticResult("kb-a", "doc-a", "c-a-dup", "Shared evidence passage", 9),
			},
			"kb-b": {
				syntheticResult("kb-b", "doc-b", "c-b", "Shared evidence passage", 8),
			},
			"kb-c": {
				syntheticResult("kb-c", "doc-c", "c-c", "Procedure C", 7),
				syntheticResult("kb-c", "doc-unrelated", "c-unrelated", "Unrelated candidate", 1),
			},
		},
		modelID: map[string]string{"kb-a": "embed-a", "kb-b": "embed-a", "kb-c": "embed-c"},
		calls:   map[string]int{},
		// Controlled slow target: the isolated embedding group answers after
		// a bounded delay under the same round deadline.
		onSearch: func(ctx context.Context, id string, _ types.SearchParams) {
			if id == "kb-c" {
				select {
				case <-time.After(15 * time.Millisecond):
				case <-ctx.Done():
				}
			}
		},
	}
	policy := scopePolicy{
		"kb-a": {Mode: access.WebDocumentsSelected, IDs: []string{"doc-a"}},
		"kb-b": {Mode: access.WebDocumentsSelected, IDs: []string{"doc-b"}},
		"kb-c": {Mode: access.WebDocumentsSelected, IDs: []string{"doc-c"}},
	}
	targets := types.SearchTargets{
		{Type: types.SearchTargetTypeKnowledge, KnowledgeBaseID: "kb-a", TenantID: 1, KnowledgeIDs: []string{"doc-a"}},
		{Type: types.SearchTargetTypeKnowledge, KnowledgeBaseID: "kb-b", TenantID: 2, KnowledgeIDs: []string{"doc-b"}},
		{Type: types.SearchTargetTypeKnowledge, KnowledgeBaseID: "kb-c", TenantID: 3, KnowledgeIDs: []string{"doc-c"}},
	}
	baselineSvc := &crossSpaceKBService{KBs: svc.KBs, Results: map[string][]*types.SearchResult{}, modelID: svc.modelID}
	for _, kbID := range []string{"kb-a", "kb-b"} {
		baselineSvc.Results[kbID] = svc.Results[kbID]
	}
	baseline := runScopedEngine(t, user, members, kbs[:2], docs[:2], baselineSvc, targets[:2], policy,
		types.KnowledgeScopeModeAllAccessibleWorkspaces, &mockChat{responses: []mockResponse{
			retrievalToolResponse("baseline", "search_knowledge", `{"query":"procedure","limit":10}`),
			plainAnswerResponse("baseline answer"),
		}}, start)
	require.NoError(t, baseline.err)
	require.NotEmpty(t, baseline.evidence)
	result := runScopedEngine(t, user, members, kbs, docs, svc, targets, policy,
		types.KnowledgeScopeModeAllAccessibleWorkspaces,
		&mockChat{responses: []mockResponse{
			retrievalToolResponse("call-1", "search_knowledge", `{"query":"procedure","limit":10}`),
			plainAnswerResponse("amplified answer"),
		}}, start)
	require.NoError(t, result.err, "authorized range amplification must not become a permission error")
	require.True(t, result.state.IsComplete)
	require.Equal(t, "amplified answer", result.answerText)
	require.Empty(t, result.toolFailures)
	for source, body := range baseline.evidence {
		require.Equal(t, body, result.evidence[source], "range amplification must preserve each baseline source/body")
	}
	expectedEvidence := map[string]string{}
	for source, body := range baseline.evidence {
		expectedEvidence[source] = body
	}
	expectedEvidence["doc-c/c-c"] = "Title doc-c\nProcedure C"
	require.Equal(t, expectedEvidence, result.evidence, "only authorized new evidence may extend the baseline")

	// Instrument only actual calls into the fake HybridSearch service.
	require.Equal(t, 3, result.hybridCalls)
	require.Len(t, result.deadlines, 3)
	baseDeadline := start.Add(retrievalTurnBudget)
	for _, deadline := range result.deadlines {
		require.False(t, deadline.IsZero())
		require.LessOrEqual(t, time.Until(deadline), time.Until(baseDeadline)+2*time.Second)
	}
	require.Greater(t, result.rawRows, result.toolRows,
		"duplicate/unrelated candidates were deduplicated by the real search tool")
	require.Equal(t, 2, len(result.modelGroups),
		"range amplification spans two embedding model groups")
	require.Equal(t, 1, result.evidenceRounds,
		"one retrieval batch supplied the evidence")
}

func TestWebScopedRevocationThroughAgentEngineFailsClosed(t *testing.T) {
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
			"kb-a": {syntheticResult("kb-a", "doc-a", "c-a", "Shared evidence", 10)},
			"kb-b": {syntheticResult("kb-b", "doc-b", "c-b", "Procedure B secret", 9)},
		},
		calls: map[string]int{},
	}
	// We construct the engine first, then delete workspace 2 membership before
	// execution, so the live revalidation sees a revoked grant (not user.IsActive).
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
	delete(members, 2)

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
		plainAnswerResponse("should never complete"),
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
	require.ErrorIs(t, runErr, access.ErrForbidden)
	require.False(t, state.IsComplete)
	require.Empty(t, state.FinalAnswer)
	require.Zero(t, doneCount, "revoked source must not emit a completed answer")
	require.Empty(t, state.KnowledgeRefs)
}

func TestWebScopedCoverageFailureThroughAgentEngineFailsClosed(t *testing.T) {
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
			"kb-b": {syntheticResult("kb-b", "doc-b", "c-b", "Never returned", 9)},
		},
		failByKB: map[string]error{"kb-b": errors.New("vector store unavailable")},
		calls:    map[string]int{},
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
		plainAnswerResponse("should never complete from partial coverage"),
	}}, withMaxIterations(60))
	engine.toolRegistry = registry
	engine.now = clock.Now
	var doneCount int
	var answer stringsBuilder
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		data := evt.Data.(event.AgentFinalAnswerData)
		if data.Done {
			doneCount++
		} else {
			answer.WriteString(data.Content)
		}
		return nil
	})
	state, runErr := engine.executeLoop(ctx, &types.AgentState{}, "Explain the procedure",
		emptyMessages(), nil, "sess", "msg")
	require.Error(t, runErr)
	require.ErrorIs(t, runErr, access.ErrWebKnowledgeCoverageIncomplete)
	require.False(t, state.IsComplete)
	require.Empty(t, state.FinalAnswer)
	require.Zero(t, doneCount)
	require.NotContains(t, answer.String(), "Cached partial evidence",
		"coverage failure must not synthesize from cached partial evidence")
}

// tiny local builder to avoid importing strings just for one accumulator
type stringsBuilder struct{ b []byte }

func (s *stringsBuilder) WriteString(v string) { s.b = append(s.b, v...) }
func (s *stringsBuilder) String() string       { return string(s.b) }

func scopedBudgetResponses() []mockResponse {
	read := retrievalToolResponse("read-1", "read_document", `{"id":"doc-1"}`)
	second := retrievalToolResponse("read-2", "read_document", `{"id":"doc-2"}`)
	read.chunks[0].ToolCalls = append(read.chunks[0].ToolCalls, second.chunks[0].ToolCalls...)
	out := []mockResponse{read}
	for i := 0; i < 6; i++ {
		out = append(out,
			retrievalToolResponse(fmt.Sprintf("call-%d",
				i),
				"search_knowledge",
				`{"query":"procedure","limit":10}`))
	}
	return append(out, plainAnswerResponse(`procedure answer <ref id="c1"/><ref id="c2"/>`))
}
