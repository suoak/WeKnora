package agent

import (
	"context"
	"fmt"
	"testing"
	"time"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestGenerationReserveDefaultBudgetHasDecisionWindow(t *testing.T) {
	start := time.Now()
	p := &retrievalProgress{started: start, completeSearchEvidence: true}
	// A bounded tool-capable decision needs room before the hard retrieval
	// deadline. Its admission lead is half the existing synthesis budget.
	reserve := start.Add(retrievalTurnBudget - retrievalSynthesisBudget/2)
	require.False(t, p.reserveGeneration(reserve.Add(-time.Nanosecond)))
	require.True(t, p.reserveGeneration(reserve))
	require.True(t, p.reserveGeneration(start.Add(retrievalTurnBudget-time.Nanosecond)))
	require.False(t, p.reserveGeneration(start.Add(retrievalTurnBudget)))
	require.Equal(t, start.Add(240*time.Second), p.overallDeadline())
	require.Equal(t, 60*time.Second, p.synthesisDeadline(reserve).Sub(reserve))
	p.accessDenied = access.ErrForbidden
	require.False(t, p.reserveGeneration(reserve))
	p.accessDenied = nil
	p.completeSearchEvidence = false
	require.False(t, p.reserveGeneration(reserve))
}

func TestGenerationReserveDefaultBudgetPreservesFinalBody(t *testing.T) {
	clock := newVirtualClock()
	start := clock.Now()
	model := &boundedReserveChat{reserveRegressionChat: &reserveRegressionChat{mockChat: &mockChat{}, clock: clock}}
	// After 2 * 40s, remaining=100s lies between two and three observed
	// round costs. Admit the existing decision now, not another ordinary call.
	for i := 0; i < 2; i++ {
		model.responses = append(model.responses, retrievalToolResponse(fmt.Sprint("default-budget-", i),
			"search_knowledge", `{"query":"new lead"}`))
	}
	model.responses = append(model.responses, plainAnswerResponse("Verified default-window body"))
	e := newTestEngine(t, model, withMaxIterations(10))
	e.now = clock.Now
	search := newResultSequenceTool("search_knowledge", generationWorkflowSearchData)
	search.onCall = func(int) { clock.Advance(40 * time.Second) }
	registerGenerationDefaultTools(e, search)
	s, err := e.executeLoop(context.Background(), &types.AgentState{}, "summarize",
		emptyMessages(), nil, "s", "m")
	require.NoError(t, err)
	require.Equal(t, 2, search.count())
	require.Equal(t, 2, model.ordinary)
	require.Equal(t, 1, model.decisions)
	require.Equal(t, start.Add(130*time.Second), model.decisionDeadline)
	require.True(t, model.decisionDeadline.Before(start.Add(retrievalTurnBudget)))
	require.Equal(t, start.Add(140*time.Second), model.finalDeadline)
	require.False(t, model.finalDeadline.After(start.Add(retrievalOverallBudget)))
	require.Equal(t, 1, model.final)
	require.Equal(t, "Verified default-window body", s.FinalAnswer)
	require.True(t, s.IsComplete)
}

func TestGenerationReserveDefaultBudgetKeepsAmpleFinalWindow(t *testing.T) {
	start := time.Now()
	for _, budgets := range []retrievalBudgets{
		{retrieve: 200 * time.Millisecond, synthesis: 2 * time.Second, overall: 10 * time.Second},
		{retrieve: 100 * time.Millisecond, synthesis: 500 * time.Millisecond, overall: time.Second},
		{retrieve: 100 * time.Millisecond, synthesis: 500 * time.Millisecond, overall: 600 * time.Millisecond},
	} {
		p := &retrievalProgress{started: start, budgets: budgets, completeSearchEvidence: true}
		require.False(t, p.reserveGeneration(start), "a search cannot consume the next ordinary round at startup")
		require.False(t, p.reserveGeneration(start.Add(budgets.retrieve-time.Nanosecond)))
		require.Equal(t, start.Add(budgets.retrieve), p.retrievalDeadline())
		require.Equal(t, start.Add(budgets.overall), p.overallDeadline())
	}
}

func TestGenerationReserveDefaultBudgetKeepsRequiredRead(t *testing.T) {
	for _, outcome := range []string{"body", "failed", "metadata", "partial", "revoked", "late"} {
		t.Run(outcome, func(t *testing.T) {
			clock := newVirtualClock()
			start := clock.Now()
			model := &mockChat{}
			for i := 0; i < 3; i++ {
				model.responses = append(model.responses, retrievalToolResponse(fmt.Sprint("required-", i),
					"search_knowledge", `{"query":"lead"}`))
			}
			model.responses = append(model.responses,
				retrievalToolResponse("required-read", "read_document", `{"knowledge_id":"workflow-doc"}`),
				plainAnswerResponse("Required detail verified"))
			e := newRetrievalTestEngine(t, model, clock)
			search := newResultSequenceTool("search_knowledge", generationWorkflowSearchData)
			search.onCall = func(int) { clock.Advance(50 * time.Second) }
			registered := registerGenerationDefaultTools(e, search)
			read := registered[agenttools.ToolReadDocument]
			observed := observeGenerationReadDeadline(e, read)
			read.result = func(int) (*types.ToolResult, error) {
				if outcome == "failed" {
					return &types.ToolResult{Error: "synthetic unavailable"}, nil
				}
				if outcome == "revoked" {
					return nil, access.ErrForbidden
				}
				data := map[string]any{"knowledge_id": "workflow-doc", "content": "verified required body"}
				if outcome == "metadata" {
					delete(data, "content")
				}
				if outcome == "partial" {
					data["truncated"] = true
				}
				if outcome == "late" {
					clock.Advance(16 * time.Second)
				}
				return &types.ToolResult{Success: true, Data: data}, nil
			}
			s, err := e.executeLoop(context.Background(), &types.AgentState{}, "read necessary detail",
				emptyMessages(), nil, "s", "m")
			require.Equal(t, 3, search.count())
			require.Equal(t, 1, read.count(), "search success cannot replace the required read")
			requireGenerationReadEarliestDeadline(t, observed, start.Add(165*time.Second))
			if outcome == "body" {
				require.NoError(t, err)
				require.True(t, s.IsComplete)
				require.Equal(t, "Required detail verified", s.FinalAnswer)
				require.Equal(t, 5, model.callCount)
			} else {
				require.Error(t, err)
				require.False(t, s.IsComplete)
				require.Empty(t, s.FinalAnswer)
				require.Empty(t, s.KnowledgeRefs)
				require.Equal(t, 4, model.callCount, "invalid required work must never admit final generation")
			}
		})
	}
}
