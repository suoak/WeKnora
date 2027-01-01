package agent

import (
	"context"
	"fmt"
	"testing"
	"time"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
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
		require.False(t, completeSearchBatch([]types.ToolCall{{
			Name:   "search_knowledge",
			Result: &types.ToolResult{Success: true, Data: full},
		}}), "%v", data)
	}
}

func TestGenerationReserveRequiredReadMustValidate(t *testing.T) {
	for _, failure := range []string{"failed", "partial", "metadata", "revoked", "cancelled", "late"} {
		t.Run(failure, func(t *testing.T) {
			clock := newVirtualClock()
			start := clock.Now()
			model := &mockChat{}
			for i := 0; i < 3; i++ {
				model.responses = append(model.responses, retrievalToolResponse(fmt.Sprint(i),
					"search_knowledge", `{"query":"lead"}`))
			}
			model.responses = append(model.responses, retrievalToolResponse("read", "read_document",
				`{"knowledge_id":"workflow-doc"}`), plainAnswerResponse("must not commit"))
			e := newRetrievalTestEngine(t, model, clock)
			search := newResultSequenceTool("search_knowledge", generationWorkflowSearchData)
			search.onCall = func(int) { clock.Advance(50 * time.Second) }
			registered := registerGenerationDefaultTools(e, search)
			parent, cancel := context.WithDeadline(context.Background(), start.Add(200*time.Second))
			defer cancel()
			read := registered[agenttools.ToolReadDocument]
			read.result = func(int) (*types.ToolResult, error) {
				switch failure {
				case "failed":
					return &types.ToolResult{Error: "document unavailable"}, nil
				case "revoked":
					return &types.ToolResult{Error: "knowledge access changed"}, nil
				case "cancelled":
					cancel()
				case "late":
					clock.Advance(30 * time.Second)
				}
				data := map[string]any{"knowledge_id": "workflow-doc", "content": "verified detail"}
				if failure == "partial" {
					data["truncated"] = true
				}
				if failure == "metadata" {
					delete(data, "content")
				}
				return &types.ToolResult{Success: true, Data: data}, nil
			}
			s, err := e.executeLoop(parent, &types.AgentState{}, "read the necessary detail",
				emptyMessages(), nil, "s", "m")
			require.Error(t, err)
			require.False(t, s.IsComplete)
			require.Empty(t, s.FinalAnswer)
			require.Equal(t, 3, search.count())
			require.Equal(t, 1, read.count())
			require.Equal(t, 4, model.callCount, "failed required reads cannot trigger final generation")
		})
	}
}

func TestGenerationReserveCannotMaskHardDeadline(t *testing.T) {
	start := time.Now()
	p := &retrievalProgress{started: start, parentDeadline: start.Add(200 * time.Second), completeSearchEvidence: true}
	require.False(t, p.reserveGeneration(start.Add(retrievalTurnBudget)))
	require.Equal(t, retrievalStopRetrievalDeadline, p.markStop(start.Add(retrievalTurnBudget),
		retrievalStopGenerationReserve))
}

func TestGenerationReserveTerminalRetainsCause(t *testing.T) {
	clock := newVirtualClock()
	e := newRetrievalTestEngine(t, &mockChat{}, clock)
	guards := &loopGuards{retrieval: retrievalProgress{
		started:    clock.Now(),
		stopReason: retrievalStopGenerationReserve,
	}}
	parent, cancel := context.WithCancel(context.Background())
	cancel()
	failure := e.lifecycleFailure(parent, &types.AgentState{}, guards, context.Canceled, time.Now())
	require.Equal(t, "parent_cancelled", failure.StopReason)
	require.Equal(t, "parent", failure.DeadlineOrigin)
	failure = e.lifecycleFailure(context.Background(), &types.AgentState{}, guards,
		context.DeadlineExceeded, time.Now())
	require.Equal(t, "overall_deadline", failure.StopReason)
	require.Equal(t, "parent", failure.DeadlineOrigin)
	normalized := types.NormalizeMessageExecutionTerminal(
		&types.MessageExecutionTerminal{StopReason: "generation_reserve"})
	require.Equal(t, "generation_reserve", normalized.StopReason)
}

func TestGenerationReserveDecisionTimeoutFailsClosed(t *testing.T) {
	for _, ignoresDeadline := range []bool{false, true} {
		t.Run(map[bool]string{false: "child_deadline", true: "ignores_cancellation"}[ignoresDeadline],
			func(t *testing.T) {
				clock := newVirtualClock()
				start := clock.Now()
				legacy := &reserveRegressionChat{mockChat: &mockChat{}, clock: clock}
				for i := 0; i < 3; i++ {
					legacy.responses = append(legacy.responses, retrievalToolResponse("s",
						"search_knowledge", `{"query":"lead"}`))
				}
				legacy.responses = append(legacy.responses, plainAnswerResponse("must not fabricate completion"))
				bounded := &decisionLeadStallChat{reserveRegressionChat: legacy, ignore: ignoresDeadline}
				e := newTestEngine(t, bounded, withMaxIterations(60))
				e.now = clock.Now
				search := newResultSequenceTool("search_knowledge", generationWorkflowSearchData)
				search.onCall = func(int) { clock.Advance(35 * time.Second) }
				registerGenerationDefaultTools(e, search)
				parent, cancel := context.WithDeadline(context.Background(), start.Add(200*time.Second))
				defer cancel()
				s, err := e.executeLoop(parent, &types.AgentState{},
					"read any necessary detail before answering", emptyMessages(), nil, "s", "m")
				require.Error(t, err)
				require.False(t, s.IsComplete)
				require.Empty(t, s.FinalAnswer)
				require.Equal(t, 3, search.count())
				require.Equal(t, 3, legacy.ordinary)
				require.Equal(t, 1, bounded.decisions, "one exact-current-prompt decision, with no retry")
				require.Equal(t, start.Add(105*time.Second), bounded.decisionAt)
				require.Equal(t, start.Add(142500*time.Millisecond), bounded.decisionDeadline)
				require.Zero(t, legacy.final)
				if !ignoresDeadline {
					require.Equal(t, bounded.decisionDeadline, clock.Now())
					require.True(t, clock.Now().Before(start.Add(retrievalTurnBudget)))
				} else {
					require.Equal(t, start.Add(165*time.Second), clock.Now())
					require.Equal(t, 60*time.Second, clock.Now().Sub(bounded.decisionAt))
					require.True(t, clock.Now().After(bounded.decisionDeadline))
					require.True(t, clock.Now().Before(start.Add(200*time.Second)))
				}
				require.Equal(t, "retrieval_deadline", s.LifecycleFailure.StopReason)
				require.Equal(t, "retrieval_child", s.LifecycleFailure.DeadlineOrigin)
			})
	}
}
