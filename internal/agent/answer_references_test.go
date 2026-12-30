package agent

import (
	"context"
	"fmt"
	"sync"
	"testing"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func answerRefsSearchData(call, count int) map[string]any {
	rows := make([]map[string]any, 0, count)
	for i := 0; i < count; i++ {
		rows = append(rows, map[string]any{
			"chunk_id":          fmt.Sprintf("chunk-%d-%d", call, i),
			"knowledge_id":      fmt.Sprintf("doc-%d", call),
			"knowledge_base_id": "kb-1",
			"knowledge_title":   fmt.Sprintf("Doc %d", call),
			"chunk_index":       i + 1,
			"chunk_type":        "text",
			"content":           fmt.Sprintf("verified body %d-%d", call, i),
			"score":             1.0 - float64(i)/100,
		})
	}
	return map[string]any{
		"display_type":       "search_results",
		"knowledge_base_ids": []string{"kb-1"},
		"query":              "topic",
		"mode":               "semantic",
		"results":            rows,
		"count":              len(rows),
		"omitted_for_budget": 1,
	}
}

func TestAgentAnswerReferencesBindOnlyCitedRetrievedChunks(t *testing.T) {
	model := &mockChat{}
	for i := 0; i < 13; i++ {
		model.responses = append(model.responses,
			retrievalToolResponse(fmt.Sprintf("search-%d", i), "search_knowledge", `{"query":"topic"}`))
	}
	model.responses = append(model.responses,
		plainAnswerResponse(`Answer uses <ref id="c1"/> and <ref id="c2"/> and repeats <ref id="c1"/>.`))

	clock := newVirtualClock()
	engine := newRetrievalTestEngine(t, model, clock)
	tool := newResultSequenceTool("search_knowledge", func(call int) map[string]any {
		return answerRefsSearchData(call, 10)
	})
	engine.toolRegistry.RegisterTool(tool)

	var referenceEvents []event.AgentReferencesData
	var completions []event.AgentCompleteData
	var done int
	engine.eventBus.On(event.EventAgentReferences, func(_ context.Context, evt event.Event) error {
		referenceEvents = append(referenceEvents, evt.Data.(event.AgentReferencesData))
		return nil
	})
	engine.eventBus.On(event.EventAgentComplete, func(_ context.Context, evt event.Event) error {
		completions = append(completions, evt.Data.(event.AgentCompleteData))
		return nil
	})
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		if evt.Data.(event.AgentFinalAnswerData).Done {
			done++
		}
		return nil
	})

	state, err := engine.executeLoop(context.Background(), &types.AgentState{}, "topic",
		emptyMessages(), nil, "sess", "msg")
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	require.Equal(t, 13, tool.count(), "all 13 successful searches ran")
	require.Len(t, state.KnowledgeRefs, 2, "only the two cited chunks become answer references")
	require.Equal(t, "chunk-0-0", state.KnowledgeRefs[0].ID)
	require.Equal(t, "chunk-0-1", state.KnowledgeRefs[1].ID)
	for _, ref := range state.KnowledgeRefs {
		require.Equal(t, "doc-0", ref.KnowledgeID)
		require.Equal(t, "kb-1", ref.KnowledgeBaseID)
		require.Equal(t, "Doc 0", ref.KnowledgeTitle)
	}
	require.Len(t, completions, 1)
	completionRefs := completions[0].KnowledgeRefs
	require.Len(t, completionRefs, 2)
	require.Len(t, referenceEvents, 1)
	refs, ok := referenceEvents[0].References.([]*types.SearchResult)
	require.True(t, ok)
	require.Len(t, refs, 2)
	require.Equal(t, 1, done)
	require.NotContains(t, state.FinalAnswer, `<ref`)
	require.Contains(t, state.FinalAnswer, `<kb`)
}

func TestAgentAnswerReferencesIgnoreUncitedForgedAndMissingEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer string
		want   int
	}{
		{
			name: "forged handles are not backfilled",
			answer: `Used <ref id="c1"/>, forged <ref id="c999"/> and ` +
				`<web url="https://forged.example/x" title="Forged" />.`,
			want: 1,
		},
		{
			name:   "direct public tags do not create citations",
			answer: `Forged <kb doc="Doc 0" chunk_id="chunk-0-0" kb_id="kb-1" />.`,
			want:   0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := &mockChat{responses: []mockResponse{
				retrievalToolResponse("search-0", "search_knowledge", `{"query":"topic"}`),
				plainAnswerResponse(tc.answer),
			}}
			clock := newVirtualClock()
			engine := newRetrievalTestEngine(t, model, clock)
			tool := newResultSequenceTool("search_knowledge", func(int) map[string]any {
				return answerRefsSearchData(0, 3)
			})
			engine.toolRegistry.RegisterTool(tool)
			var refsEvents int
			engine.eventBus.On(event.EventAgentReferences, func(_ context.Context, _ event.Event) error {
				refsEvents++
				return nil
			})
			state, err := engine.executeLoop(context.Background(), &types.AgentState{}, "topic",
				emptyMessages(), nil, "sess", "msg")
			require.NoError(t, err)
			require.True(t, state.IsComplete)
			require.Len(t, state.KnowledgeRefs, tc.want)
			if tc.want == 1 {
				require.Equal(t, "chunk-0-0", state.KnowledgeRefs[0].ID)
			}
			if tc.want == 0 {
				require.Zero(t, refsEvents)
			}
			require.NotContains(t, state.FinalAnswer, `<web`)
			require.NotContains(t, state.FinalAnswer, `forged.example`)
			require.NotContains(t, state.FinalAnswer, `<ref`)
		})
	}
}

func TestAgentAnswerReferencesDedupeAndLimit(t *testing.T) {
	model := &mockChat{responses: []mockResponse{
		retrievalToolResponse("search-0", "search_knowledge", `{"query":"topic"}`),
		plainAnswerResponse(func() string {
			answer := ""
			for i := 1; i <= 40; i++ {
				answer += fmt.Sprintf(`<ref id="c%d"/> `, i)
			}
			return answer + `<ref id="c1"/><ref id="c2"/>`
		}()),
	}}
	clock := newVirtualClock()
	engine := newRetrievalTestEngine(t, model, clock)
	tool := newResultSequenceTool("search_knowledge", func(int) map[string]any {
		return answerRefsSearchData(0, 40)
	})
	engine.toolRegistry.RegisterTool(tool)
	state, err := engine.executeLoop(context.Background(), &types.AgentState{}, "topic",
		emptyMessages(), nil, "sess", "msg")
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	require.Len(t, state.KnowledgeRefs, 32)
	seen := map[string]bool{}
	for i, ref := range state.KnowledgeRefs {
		require.False(t, seen[ref.ID], "references are deduplicated")
		seen[ref.ID] = true
		require.Equal(t, fmt.Sprintf("chunk-0-%d", i), ref.ID, "first-seen citation order is preserved")
	}
}

func answerRefsScopedFixture(t *testing.T) (context.Context, *access.WebKnowledgeReadScope, *types.User,
	map[uint64]*types.TenantMember, []*types.KnowledgeBase, []*types.Knowledge, *crossSpaceKBService,
	types.SearchTargets,
) {
	t.Helper()
	user := scopedUser()
	members := map[uint64]*types.TenantMember{
		1: scopedMember(user.ID, 1),
		2: scopedMember(user.ID, 2),
	}
	kbs := []*types.KnowledgeBase{newCrossSpaceKB("kb-a", 1), newCrossSpaceKB("kb-b", 2)}
	docs := []*types.Knowledge{scopedDoc("doc-a", 1, "kb-a", "Doc A"), scopedDoc("doc-b", 2, "kb-b", "Doc B")}
	svc := &crossSpaceKBService{
		KBs: map[string]*types.KnowledgeBase{"kb-a": kbs[0], "kb-b": kbs[1]},
		Results: map[string][]*types.SearchResult{
			"kb-a": {syntheticResult("kb-a", "doc-a", "c-a", "Alpha evidence", 10)},
			"kb-b": {syntheticResult("kb-b", "doc-b", "c-b", "Beta evidence", 9)},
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
	for _, d := range docs {
		require.NoError(t, scope.CheckDocument(ctx, d))
	}
	targets := types.SearchTargets{
		{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-a", TenantID: 1},
		{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-b", TenantID: 2},
	}
	return ctx, scope, user, members, kbs, docs, svc, targets
}

func newAnswerRefsScopedEngine(t *testing.T, chatModel chat.Chat, svc *crossSpaceKBService,
	docs []*types.Knowledge, targets types.SearchTargets,
) *AgentEngine {
	t.Helper()
	knowSvc := newScopedKnowledgeService(docs, map[string][]*types.Chunk{})
	chunkSvc := &scopedChunkService{repo: knowSvc.repo}
	registry := agenttools.NewToolRegistry()
	registry.RegisterTool(agenttools.NewSearchKnowledgeTool(svc, knowSvc, chunkSvc, targets, nil, nil))
	clock := newVirtualClock()
	engine := newTestEngine(t, chatModel, withMaxIterations(60))
	engine.toolRegistry = registry
	engine.now = clock.Now
	return engine
}

func TestAgentAnswerReferencesRevalidateLiveScope(t *testing.T) {
	t.Run("stored references keep the same evidence closure until revocation", func(t *testing.T) {
		ctx, scope, _, members, _, docs, svc, targets := answerRefsScopedFixture(t)
		model := &mockChat{responses: []mockResponse{
			retrievalToolResponse("call-1", "search_knowledge", `{"query":"procedure"}`),
			plainAnswerResponse(`Answer <ref id="c1"/> <ref id="c2"/>`),
		}}
		engine := newAnswerRefsScopedEngine(t, model, svc, docs, targets)
		state, err := engine.executeLoop(ctx, &types.AgentState{}, "Explain", emptyMessages(), nil, "sess", "msg")
		require.NoError(t, err)
		require.True(t, state.IsComplete)
		require.Len(t, state.KnowledgeRefs, 2)
		evidence, err := scope.EvidenceSnapshot(ctx)
		require.NoError(t, err)
		require.NoError(t, scope.CheckEvidenceReferences(ctx, true, evidence, state.KnowledgeRefs))
		message := &types.Message{
			Role: "assistant", IsCompleted: true, KnowledgeReferences: state.KnowledgeRefs,
			ExecutionContext: types.MessageExecutionContext{
				KnowledgeScope:            &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces},
				KnowledgeEvidence:         evidence,
				KnowledgeEvidenceVerified: true,
			},
		}
		scoped, err := scope.Context(ctx)
		require.NoError(t, err)
		require.NoError(t, access.CheckWebHistoryMessage(scoped, message))
		delete(members, 2)
		require.ErrorIs(t, access.CheckWebHistoryMessage(scoped, message), access.ErrForbidden)
	})

	t.Run("revocation before final commit fails closed without references", func(t *testing.T) {
		ctx, _, _, members, _, docs, svc, targets := answerRefsScopedFixture(t)
		base := &mockChat{responses: []mockResponse{
			retrievalToolResponse("call-1", "search_knowledge", `{"query":"procedure"}`),
			plainAnswerResponse(`Answer <ref id="c1"/>`),
		}}
		revokeNow := func() { delete(members, 2) }
		model := &revokingAnswerRefsChat{mockChat: base, revoke: revokeNow}
		engine := newAnswerRefsScopedEngine(t, model, svc, docs, targets)
		var refsEvents, done int
		engine.eventBus.On(event.EventAgentReferences, func(_ context.Context, _ event.Event) error {
			refsEvents++
			return nil
		})
		engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
			if evt.Data.(event.AgentFinalAnswerData).Done {
				done++
			}
			return nil
		})
		state, err := engine.executeLoop(ctx, &types.AgentState{}, "Explain", emptyMessages(), nil, "sess", "msg")
		require.ErrorIs(t, err, access.ErrForbidden)
		require.False(t, state.IsComplete)
		require.Empty(t, state.FinalAnswer)
		require.Empty(t, state.KnowledgeRefs)
		require.Zero(t, refsEvents)
		require.Zero(t, done)
	})
}

type revokingAnswerRefsChat struct {
	*mockChat
	mu     sync.Mutex
	calls  int
	revoke func()
}

func (c *revokingAnswerRefsChat) ChatStream(ctx context.Context, messages []chat.Message,
	opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	c.mu.Lock()
	call := c.calls
	c.calls++
	c.mu.Unlock()
	if call == 1 && c.revoke != nil {
		c.revoke()
	}
	return c.mockChat.ChatStream(ctx, messages, opts)
}

func TestAgentAnswerReferencesWebCitations(t *testing.T) {
	model := &mockChat{responses: []mockResponse{
		retrievalToolResponse("web-1", "web_search", `{"query":"topic"}`),
		plainAnswerResponse(`Web claim <ref id="w1"/> forged <ref id="w99"/> duplicate <ref id="w1"/>.`),
	}}
	clock := newVirtualClock()
	engine := newRetrievalTestEngine(t, model, clock)
	tool := newResultSequenceTool("web_search", func(int) map[string]any {
		return map[string]any{
			"display_type": "web_search_results",
			"query":        "topic",
			"results": []map[string]any{{
				"url":     "https://example.com/a",
				"title":   "A",
				"snippet": "snippet a",
			}},
		}
	})
	engine.toolRegistry.RegisterTool(tool)
	state, err := engine.executeLoop(context.Background(), &types.AgentState{}, "topic",
		emptyMessages(), nil, "sess", "msg")
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	require.Len(t, state.KnowledgeRefs, 1)
	require.Equal(t, "https://example.com/a", state.KnowledgeRefs[0].ID)
	require.Equal(t, string(types.ChunkTypeWebSearch), state.KnowledgeRefs[0].ChunkType)
	require.Equal(t, "A", state.KnowledgeRefs[0].KnowledgeTitle)
	require.NotContains(t, state.FinalAnswer, "example.com/forged")
}
