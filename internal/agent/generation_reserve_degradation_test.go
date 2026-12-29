package agent

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestGenerationReserveRejectsDegradedSearch(t *testing.T) {
	for _, data := range []map[string]any{
		{"mode_fallbacks": []map[string]any{{"mode": "semantic"}}},
		{"requested_mode": "keyword", "mode": "semantic"},
		{"rerank_degraded": true},
		{"rerank_outcome": "model_error"},
		{"rerank_outcome": "threshold_degraded"},
		{"rerank_outcome": "fallback_top1"},
	} {
		full := generationWorkflowSearchData(1)
		for key, value := range data {
			full[key] = value
		}
		require.False(t, completeSearchBatch([]types.ToolCall{{Name: "search_knowledge", Result: &types.ToolResult{Success: true, Data: full}}}), "%v", data)
	}
}

func TestGenerationReserveTerminalRetainsCause(t *testing.T) {
	clock := newVirtualClock()
	e := newRetrievalTestEngine(t, &mockChat{}, clock)
	guards := &loopGuards{retrieval: retrievalProgress{started: clock.Now(), stopReason: retrievalStopGenerationReserve}}
	parent, cancel := context.WithCancel(context.Background())
	cancel()
	failure := e.lifecycleFailure(parent, &types.AgentState{}, guards, context.Canceled, time.Now())
	require.Equal(t, "parent_cancelled", failure.StopReason)
	require.Equal(t, "parent", failure.DeadlineOrigin)
	failure = e.lifecycleFailure(context.Background(), &types.AgentState{}, guards, context.DeadlineExceeded, time.Now())
	require.Equal(t, "overall_deadline", failure.StopReason)
	require.Equal(t, "parent", failure.DeadlineOrigin)
	normalized := types.NormalizeMessageExecutionTerminal(&types.MessageExecutionTerminal{StopReason: "generation_reserve"})
	require.Equal(t, "generation_reserve", normalized.StopReason)
}

func TestGenerationReserveDecisionTimeoutFailsClosed(t *testing.T) {
	for _, ignoresDeadline := range []bool{false, true} {
		t.Run(map[bool]string{false: "child_deadline", true: "ignores_cancellation"}[ignoresDeadline], func(t *testing.T) {
			clock := newVirtualClock()
			start := clock.Now()
			legacy := &reserveRegressionChat{mockChat: &mockChat{}, clock: clock}
			for i := 0; i < 4; i++ {
				legacy.responses = append(legacy.responses, retrievalToolResponse("s", "search_knowledge", `{"query":"lead"}`))
			}
			legacy.responses = append(legacy.responses, plainAnswerResponse("must not fabricate completion"))
			bounded := &boundedReserveChat{reserveRegressionChat: legacy, stall: true}
			e := newTestEngine(t, bounded, withMaxIterations(60))
			e.now = clock.Now
			if ignoresDeadline {
				e.chatModel = legacy
			}
			search := newResultSequenceTool("search_knowledge", generationWorkflowSearchData)
			search.onCall = func(int) { clock.Advance(35 * time.Second) }
			registerGenerationDefaultTools(e, search)
			parent, cancel := context.WithDeadline(context.Background(), start.Add(200*time.Second))
			defer cancel()
			s, err := e.executeLoop(parent, &types.AgentState{}, "read any necessary detail before answering", emptyMessages(), nil, "s", "m")
			require.Error(t, err)
			require.False(t, s.IsComplete)
			require.Empty(t, s.FinalAnswer)
			require.Equal(t, 4, search.count())
			require.Zero(t, legacy.final)
			if !ignoresDeadline {
				require.Equal(t, 1, bounded.decisions)
				require.Equal(t, bounded.decisionDeadline, clock.Now())
				require.True(t, clock.Now().Before(start.Add(retrievalTurnBudget)))
			} else {
				require.Equal(t, 5, legacy.ordinary)
				require.Equal(t, start.Add(200*time.Second), clock.Now())
			}
		})
	}
}
