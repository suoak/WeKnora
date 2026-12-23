package agent

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// Real SearchResult -> production SearchKnowledgeTool -> model context and
// retrieval tracker. The synthetic service does not replace either projection.
func TestMain9121ClockProjectionDoesNotCreateRetrievalProgress(t *testing.T) {
	row := syntheticResult("kb-a", "doc-irregular", "chunk-n7", "procedure: inspect the valve", 9)
	svc := &crossSpaceKBService{KBs: map[string]*types.KnowledgeBase{"kb-a": newCrossSpaceKB("kb-a", 1)}, Results: map[string][]*types.SearchResult{"kb-a": {row}}}
	targets := types.SearchTargets{{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-a", TenantID: 1}}
	engine := newTestEngine(t, &mockChat{})
	var actual, unchanged retrievalProgress
	var baseline types.ToolCall
	var baselineWire, baselineVisible string
	now := time.Unix(1700000000, 0)
	for i := 0; i < 8; i++ {
		stamp := now.Add(time.Duration(i) * 24 * time.Hour)
		row.ContentUpdatedAt = &stamp
		row.ContentUpdatedAtSource = []string{"content_change", "document_added"}[i%2]
		wire, err := json.Marshal(row)
		require.NoError(t, err)
		require.Contains(t, string(wire), `"content_updated_at":`)
		require.Contains(t, string(wire), `"content_updated_at_source":`)
		call := types.ToolCall{Name: "search_knowledge", Args: map[string]any{"query": "procedure"}, Result: runCrossSpaceSearch(t, targets, svc).searchResult}
		visible := engine.modelContext.ModelToolResultForTool(call.Name, call.Result)
		require.Contains(t, visible, "inspect the valve")
		if i == 0 {
			baseline = call
			baselineWire = string(wire)
			baselineVisible = visible
		} else {
			require.NotEqual(t, baselineWire, string(wire), "input presentation clock really changes")
			require.Equal(t, baselineVisible, visible, "clock is absent from production model evidence")
			require.Equal(t, retrievalResultDigest(baseline.Name, baseline.Result), retrievalResultDigest(call.Name, call.Result))
		}
		actual.observe([]types.ToolCall{call}, now)
		unchanged.observe([]types.ToolCall{baseline}, now)
		require.Equal(t, unchanged.seenCount, actual.seenCount)
		require.Equal(t, unchanged.identical, actual.identical)
		require.Equal(t, unchanged.cyclic, actual.cyclic)
		require.Equal(t, unchanged.noEvidence, actual.noEvidence)
		require.Equal(t, unchanged.exhausted(now), actual.exhausted(now))
	}
	require.Equal(t, 1, actual.seenCount)
	require.True(t, actual.exhausted(now), "clock churn must not keep retrieval alive")
	row.Content = "procedure: replace a cracked pressure sensor"
	changed := types.ToolCall{Name: "search_knowledge", Result: runCrossSpaceSearch(t, targets, svc).searchResult}
	require.NotEqual(t, retrievalResultDigest(baseline.Name, baseline.Result), retrievalResultDigest(changed.Name, changed.Result), "positive control: real body changes do count")
}

// The grant exists during the first successful real tool batch. Only after its
// event proves evidence was returned do we remove the live tenant membership.
func TestMain9121ClockedCrossSpaceRevocationMidTurnFailsClosed(t *testing.T) {
	user := scopedUser()
	members := map[uint64]*types.TenantMember{1: scopedMember(user.ID, 1), 2: scopedMember(user.ID, 2)}
	kbs := []*types.KnowledgeBase{newCrossSpaceKB("kb-a", 1), newCrossSpaceKB("kb-b", 2)}
	docs := []*types.Knowledge{scopedDoc("doc-violet", 1, "kb-a", "Valve"), scopedDoc("doc-cobalt", 2, "kb-b", "Sensor")}
	a := syntheticResult("kb-a", "doc-violet", "chunk-g3", "procedure valve inspection", 10)
	b := syntheticResult("kb-b", "doc-cobalt", "chunk-p9", "procedure sensor adjustment", 9)
	stamp := time.Unix(1700000000, 0)
	for _, row := range []*types.SearchResult{a, b} {
		row.ContentUpdatedAt = &stamp
		row.ContentUpdatedAtSource = "content_change"
	}
	svc := &crossSpaceKBService{KBs: map[string]*types.KnowledgeBase{"kb-a": kbs[0], "kb-b": kbs[1]}, Results: map[string][]*types.SearchResult{"kb-a": {a}, "kb-b": {b}}}
	model := &mockChat{responses: []mockResponse{
		usageResponse(retrievalToolResponse("first", "search_knowledge", `{"query":"procedure"}`), 7),
		usageResponse(retrievalToolResponse("after-revocation", "search_knowledge", `{"query":"sensor followup"}`), 11),
		usageResponse(plainAnswerResponse("must not succeed from revoked evidence"), 101),
	}}
	successes, failures, settlements, settledTokens := 0, 0, 0, 0
	result := runScopedEngine(t, user, members, kbs, docs, svc, types.SearchTargets{
		{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-a", TenantID: 1},
		{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-b", TenantID: 2},
	}, scopePolicy{}, types.KnowledgeScopeModeAllAccessibleWorkspaces, model, time.Now(), func(engine *AgentEngine) {
		engine.eventBus.On(event.EventAgentToolResult, func(_ context.Context, evt event.Event) error {
			data := evt.Data.(event.AgentToolResultData)
			if data.ToolName != "search_knowledge" {
				return nil
			}
			if !data.Success {
				failures++
				return nil
			}
			successes++
			require.Equal(t, 1, successes)
			require.NotNil(t, members[2], "do not revoke before the first returned evidence")
			rows, ok := data.Data["results"].([]map[string]any)
			require.True(t, ok)
			require.Len(t, rows, 2)
			require.NotNil(t, b.ContentUpdatedAt)
			require.Equal(t, "content_change", b.ContentUpdatedAtSource)
			delete(members, 2)
			return nil
		})
		engine.eventBus.On(event.EventAgentComplete, func(_ context.Context, evt event.Event) error {
			settlements++
			settledTokens = evt.Data.(event.AgentCompleteData).Usage.(*types.TokenUsage).TotalTokens
			return nil
		})
	})
	require.Equal(t, 1, successes)
	require.Equal(t, 1, failures)
	require.Nil(t, members[2])
	require.ErrorIs(t, result.err, access.ErrForbidden)
	require.False(t, result.state.IsComplete)
	require.Empty(t, result.state.FinalAnswer)
	require.Empty(t, result.state.KnowledgeRefs)
	require.Zero(t, result.doneCount)
	require.Equal(t, 2, model.callCount, "no extra synthesis or physical LLM after revocation")
	require.Equal(t, 18, result.state.TurnUsage.TotalTokens)
	require.Equal(t, 18, settledTokens)
	require.Equal(t, 1, settlements)
	require.Len(t, result.state.RoundSteps, 2)
}
