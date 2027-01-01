package agent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestGenerationReserveRequiresDistinctCallerWindow(t *testing.T) {
	start := time.Now()
	budgets := retrievalBudgets{retrieve: 9 * time.Second, synthesis: 4 * time.Second, overall: 13 * time.Second}
	for _, tc := range []struct {
		name   string
		parent time.Duration
		want   bool
	}{
		{"shorter_than_synthesis", budgets.synthesis / 2, false},
		{"synthesis_only", budgets.synthesis, false},
		{"just_below_retrieval", budgets.retrieve - time.Nanosecond, false},
		{"at_retrieval", budgets.retrieve, false},
		{"distinct_final_phase", budgets.retrieve + time.Nanosecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &retrievalProgress{
				started: start, parentDeadline: start.Add(tc.parent),
				budgets: budgets, completeSearchEvidence: true,
			}
			now := start.Add(tc.parent - min(tc.parent/2, budgets.synthesis/2))
			require.Equal(t, tc.want, p.reserveGeneration(now))
		})
	}
}

func generationWorkflowSearchData(call int) map[string]any {
	return map[string]any{"results": []map[string]any{{
		"chunk_id": fmt.Sprint("workflow-chunk-", call), "knowledge_id": "workflow-doc", "content": "verified body",
	}}}
}

func registerGenerationDefaultTools(e *AgentEngine, search *resultSequenceTool) map[string]*resultSequenceTool {
	e.toolRegistry = agenttools.NewToolRegistry()
	registered := map[string]*resultSequenceTool{agenttools.ToolSearchKnowledge: search}
	for _, name := range agenttools.DefaultAllowedTools() {
		tool := search
		if name != agenttools.ToolSearchKnowledge {
			tool = newResultSequenceTool(name, func(int) map[string]any {
				return map[string]any{"knowledge_id": "workflow-doc", "content": "required verified detail"}
			})
			registered[name] = tool
		}
		e.toolRegistry.RegisterTool(tool)
	}
	return registered
}

// boundedReserveChat recognizes the decision protocol, not call counts or
// elapsed seconds. A stalled decision observes the actual child deadline.
type boundedReserveChat struct {
	*reserveRegressionChat
	decisions        int
	decisionDeadline time.Time
	stall            bool
}

func (m *boundedReserveChat) ChatStream(ctx context.Context, messages []chat.Message,
	opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	for _, message := range messages {
		if strings.Contains(message.Content, "GENERATION_READY") {
			m.decisions++
			m.decisionDeadline, _ = ctx.Deadline()
			if m.stall {
				m.clock.Advance(m.decisionDeadline.Sub(m.clock.Now()))
				return nil, context.DeadlineExceeded
			}
			ready := &mockChat{responses: []mockResponse{plainAnswerResponse("GENERATION_READY")}}
			return ready.ChatStream(ctx, messages, opts)
		}
	}
	return m.reserveRegressionChat.ChatStream(ctx, messages, opts)
}

func TestGenerationReserveDefaultToolSurfaceStillPreservesFinalBody(t *testing.T) {
	clock := newVirtualClock()
	start := clock.Now()
	model := &boundedReserveChat{reserveRegressionChat: &reserveRegressionChat{mockChat: &mockChat{}, clock: clock}}
	// 70s leaves more than three 35s costs; 105s leaves 75s, enough for
	// the existing bounded decision but not another round followed by it.
	for i := 0; i < 3; i++ {
		model.responses = append(model.responses, retrievalToolResponse(fmt.Sprint("default-search-", i),
			"search_knowledge", `{"query":"new lead"}`))
	}
	model.responses = append(model.responses, plainAnswerResponse("Verified evidence summary"))
	e := newTestEngine(t, model, withMaxIterations(10))
	e.now = clock.Now
	search := newResultSequenceTool("search_knowledge", generationWorkflowSearchData)
	search.onCall = func(int) { clock.Advance(35 * time.Second) }
	registered := registerGenerationDefaultTools(e, search)
	require.ElementsMatch(t, agenttools.DefaultAllowedTools(), e.toolRegistry.ListTools())
	require.True(t, e.generationReserveAllowsTools())
	parent, cancel := context.WithDeadline(context.Background(), start.Add(200*time.Second))
	defer cancel()
	s, err := e.executeLoop(parent, &types.AgentState{}, "summarize", emptyMessages(), nil, "s", "m")
	require.NoError(t, err)
	require.Equal(t, 3, search.count())
	require.Equal(t, 3, model.ordinary)
	require.Equal(t, 1, model.decisions)
	require.Equal(t, start.Add(142500*time.Millisecond), model.decisionDeadline)
	require.True(t, model.decisionDeadline.After(start.Add(105*time.Second)))
	require.True(t, model.decisionDeadline.Before(start.Add(retrievalTurnBudget)))
	require.Equal(t, start.Add(165*time.Second), model.finalDeadline)
	require.False(t, model.finalDeadline.After(start.Add(200*time.Second)))
	require.Equal(t, 60*time.Second, model.finalDeadline.Sub(clock.Now()))
	require.Equal(t, 1, model.final)
	require.Equal(t, "Verified evidence summary", s.FinalAnswer)
	require.True(t, s.IsComplete)
	for name, tool := range registered {
		if name != agenttools.ToolSearchKnowledge {
			require.Zero(t, tool.count())
		}
	}
}

func TestGenerationReserveDefaultToolsKeepRequiredReadNearCallerBoundary(t *testing.T) {
	for _, offset := range []time.Duration{-time.Nanosecond, 0, time.Nanosecond, 20 * time.Second} {
		t.Run(fmt.Sprint(offset), func(t *testing.T) {
			clock := newVirtualClock()
			start := clock.Now()
			model := &mockChat{}
			for i := 0; i < 3; i++ {
				model.responses = append(model.responses,
					retrievalToolResponse(fmt.Sprint("short-search-", i), "search_knowledge", `{"query":"new lead"}`))
			}
			model.responses = append(model.responses,
				retrievalToolResponse("required-read", "read_document",
					`{"knowledge_id":"workflow-doc"}`), plainAnswerResponse("read completed"))
			e := newRetrievalTestEngine(t, model, clock)
			search := newResultSequenceTool("search_knowledge", generationWorkflowSearchData)
			searchDuration := 45 * time.Second
			if offset == 20*time.Second {
				searchDuration = 50 * time.Second
			}
			search.onCall = func(int) { clock.Advance(searchDuration) }
			registered := registerGenerationDefaultTools(e, search)
			readDeadline := observeGenerationReadDeadline(e, registered[agenttools.ToolReadDocument])
			parentDeadline := start.Add(retrievalTurnBudget + offset)
			parent, cancel := context.WithDeadline(context.Background(), parentDeadline)
			defer cancel()
			s, err := e.executeLoop(parent, &types.AgentState{}, "read the necessary detail",
				emptyMessages(), nil, "s", "m")
			require.NoError(t, err)
			require.Equal(t, 3, search.count())
			require.Equal(t, 1, registered[agenttools.ToolReadDocument].count())
			require.Equal(t, 5, model.callCount, "three searches, one tool decision/read, one validated generation")
			require.Equal(t, "read completed", s.FinalAnswer)
			require.True(t, s.IsComplete)
			for _, deadline := range registered[agenttools.ToolReadDocument].observedDeadlines() {
				require.False(t, deadline.After(parentDeadline))
			}
			approvalDeadline := minDeadline(start.Add(retrievalTurnBudget), parentDeadline)
			if offset > 0 {
				now := start.Add(3 * searchDuration)
				approvalDeadline = now.Add(start.Add(retrievalTurnBudget).Sub(now) / 2)
			}
			requireGenerationReadEarliestDeadline(t, readDeadline, approvalDeadline)
		})
	}
}

type generationReadDeadline struct {
	mu          sync.Mutex
	callEvent   time.Time
	entered     time.Time
	approval    time.Time
	execution   time.Time
	timeout     time.Duration
	hasMetadata bool
}

func observeGenerationReadDeadline(e *AgentEngine, read *resultSequenceTool) *generationReadDeadline {
	observed := &generationReadDeadline{}
	// act.go emits this event before constructing its independent per-tool
	// timeout. Tool entry is after that construction. These two real-clock
	// observations bound the construction instant without an arbitrary epsilon.
	e.eventBus.On(event.EventAgentToolCall, func(_ context.Context, evt event.Event) error {
		data, ok := evt.Data.(event.AgentToolCallData)
		if ok && data.ToolName == agenttools.ToolReadDocument {
			observed.mu.Lock()
			if observed.callEvent.IsZero() {
				observed.callEvent = time.Now()
			}
			observed.mu.Unlock()
		}
		return nil
	})
	read.observeContext = func(ctx context.Context) {
		observed.mu.Lock()
		defer observed.mu.Unlock()
		observed.entered = time.Now()
		observed.execution, _ = ctx.Deadline()
		meta, ok := agenttools.ToolExecFromContext(ctx)
		if ok && meta.ApprovalCtx != nil {
			observed.approval, observed.hasMetadata = meta.ApprovalCtx.Deadline()
			observed.timeout = meta.ExecTimeout
		}
	}
	return observed
}

func requireGenerationReadEarliestDeadline(t *testing.T, observed *generationReadDeadline, approval time.Time) {
	t.Helper()
	observed.mu.Lock()
	defer observed.mu.Unlock()
	require.True(t, observed.hasMetadata)
	require.False(t, observed.callEvent.IsZero())
	require.False(t, observed.entered.Before(observed.callEvent))
	// Pin the engine's virtual-clock budget exactly, independently of the
	// existing real-clock per-tool timeout. Neither ceiling may be widened.
	require.Equal(t, approval, observed.approval)
	require.Equal(t, defaultToolExecTimeout, observed.timeout)
	lower := minDeadline(observed.callEvent.Add(observed.timeout), approval)
	upper := minDeadline(observed.entered.Add(observed.timeout), approval)
	require.False(t, observed.execution.Before(lower),
		"unexpected earlier deadline outside the actual timeout-construction interval")
	require.False(t, observed.execution.After(upper), "tool execution cannot outlive either existing ceiling")
	if lower.Equal(upper) {
		// Both timestamps can share one clock tick even when the tool timeout wins.
		require.Equal(t, lower, observed.execution)
	}
}

func TestGenerationReserveRetrievalDeadlinePrecedesToolTimeout(t *testing.T) {
	clock := newVirtualClock()
	start := clock.Now()
	model := &mockChat{responses: []mockResponse{
		retrievalToolResponse("short-search", "search_knowledge", `{"query":"lead"}`),
		retrievalToolResponse("required-read", "read_document", `{"knowledge_id":"workflow-doc"}`),
		plainAnswerResponse("read completed"),
	}}
	e := newRetrievalTestEngine(t, model, clock)
	e.retrievalBudgets = retrievalBudgets{
		retrieve: 10 * time.Second, synthesis: 5 * time.Second,
		overall: 15 * time.Second,
	}
	search := newResultSequenceTool("search_knowledge", generationWorkflowSearchData)
	search.onCall = func(int) { clock.Advance(time.Second) }
	registered := registerGenerationDefaultTools(e, search)
	readDeadline := observeGenerationReadDeadline(e, registered[agenttools.ToolReadDocument])
	parent, cancel := context.WithDeadline(context.Background(), start.Add(30*time.Second))
	defer cancel()
	s, err := e.executeLoop(parent, &types.AgentState{}, "read the necessary detail", emptyMessages(), nil, "s", "m")
	require.NoError(t, err)
	require.Equal(t, 1, search.count())
	require.Equal(t, 1, registered[agenttools.ToolReadDocument].count())
	require.Equal(t, 3, model.callCount)
	require.True(t, s.IsComplete)
	require.Equal(t, "read completed", s.FinalAnswer)
	requireGenerationReadEarliestDeadline(t, readDeadline, start.Add(e.retrievalBudgets.retrieve))
	for _, deadline := range registered[agenttools.ToolReadDocument].observedDeadlines() {
		require.Equal(t, start.Add(e.retrievalBudgets.retrieve), deadline)
	}
}

func TestGenerationReserveDefaultToolsKeepIncompleteSearchFollowup(t *testing.T) {
	clock := newVirtualClock()
	start := clock.Now()
	model := &mockChat{}
	for i := 0; i < 4; i++ {
		model.responses = append(model.responses, retrievalToolResponse(fmt.Sprint("partial-search-", i),
			"search_knowledge", `{"query":"new lead"}`))
	}
	model.responses = append(model.responses, retrievalToolResponse("needed-read", "read_document",
		`{"knowledge_id":"workflow-doc"}`), plainAnswerResponse("followup completed"))
	e := newRetrievalTestEngine(t, model, clock)
	search := newResultSequenceTool("search_knowledge", func(i int) map[string]any {
		data := generationWorkflowSearchData(i)
		data["has_more"] = true
		return data
	})
	search.onCall = func(int) { clock.Advance(35 * time.Second) }
	registered := registerGenerationDefaultTools(e, search)
	parent, cancel := context.WithDeadline(context.Background(), start.Add(200*time.Second))
	defer cancel()
	s, err := e.executeLoop(parent, &types.AgentState{}, "finish the followup", emptyMessages(), nil, "s", "m")
	require.NoError(t, err)
	require.Equal(t, 4, search.count())
	require.Equal(t, 1, registered[agenttools.ToolReadDocument].count())
	require.Equal(t, "followup completed", s.FinalAnswer)
	require.True(t, s.IsComplete)
}

func TestGenerationReserveKeepsExternalStepAfterSeveralSearches(t *testing.T) {
	clock := newVirtualClock()
	start := clock.Now()
	model := &mockChat{}
	for i := 0; i < 4; i++ {
		model.responses = append(model.responses, retrievalToolResponse(fmt.Sprint("mixed-search-", i),
			"search_knowledge", `{"query":"new lead"}`))
	}
	model.responses = append(model.responses, retrievalToolResponse("needed-mcp", "call_mcp_tool",
		`{"server_id":"s","tool_name":"t","arguments":{}}`), plainAnswerResponse("external completed"))
	e := newRetrievalTestEngine(t, model, clock)
	search := newResultSequenceTool("search_knowledge", generationWorkflowSearchData)
	search.onCall = func(int) { clock.Advance(35 * time.Second) }
	registerGenerationDefaultTools(e, search)
	mcp := newResultSequenceTool("call_mcp_tool", func(int) map[string]any { return map[string]any{} })
	e.toolRegistry.RegisterTool(mcp)
	require.False(t, e.generationReserveAllowsTools())
	parentDeadline := start.Add(200 * time.Second)
	parent, cancel := context.WithDeadline(context.Background(), parentDeadline)
	defer cancel()
	s, err := e.executeLoop(parent, &types.AgentState{}, "complete the external step", emptyMessages(), nil, "s", "m")
	require.NoError(t, err)
	require.Equal(t, 4, search.count())
	require.Equal(t, 1, mcp.count())
	require.Equal(t, "external completed", s.FinalAnswer)
	require.True(t, s.IsComplete)
	for _, deadline := range mcp.observedDeadlines() {
		require.False(t, deadline.After(start.Add(retrievalTurnBudget)))
		require.False(t, deadline.After(parentDeadline))
	}
}
