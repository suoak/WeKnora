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
