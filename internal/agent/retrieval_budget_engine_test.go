package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/agent/approval"
	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	internalmcp "github.com/Tencent/WeKnora/internal/mcp"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/Tencent/WeKnora/internal/utils"
	sdkmcp "github.com/mark3labs/mcp-go/mcp"
	sdkserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"
)

// virtualClock lets tests advance time deterministically across an entire
// executeLoop without sleeping for real budget windows.
type virtualClock struct {
	mu  sync.Mutex
	now time.Time
}

func newVirtualClock() *virtualClock {
	// Anchor at the real wall clock so a test-local budget deadline stays in
	// the future for real context timers while tests move the virtual clock
	// explicitly.
	return &virtualClock{now: time.Now()}
}

func (c *virtualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *virtualClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// resultSequenceTool is a retrieval tool whose visible Data changes on each
// call, simulating directory pages of a growing catalog. It records the
// context deadline each execution observed so tests can assert the retrieval
// window and the tool-free synthesis window.
type resultSequenceTool struct {
	agenttools.BaseTool
	mu             sync.Mutex
	calls          int
	dataFor        func(call int) map[string]any
	onCall         func(call int)
	observeContext func(context.Context)
	result         func(call int) (*types.ToolResult, error)
	deadlines      []time.Time
}

func newResultSequenceTool(name string, dataFor func(call int) map[string]any) *resultSequenceTool {
	return &resultSequenceTool{
		BaseTool: agenttools.NewBaseTool(name, "test", json.RawMessage(`{"type":"object"}`)),
		dataFor:  dataFor,
	}
}

func (t *resultSequenceTool) Execute(ctx context.Context, _ json.RawMessage) (*types.ToolResult, error) {
	t.mu.Lock()
	call := t.calls
	t.calls++
	deadline, _ := ctx.Deadline()
	t.deadlines = append(t.deadlines, deadline)
	dataFor, onCall, result, observeContext := t.dataFor, t.onCall, t.result, t.observeContext
	t.mu.Unlock()
	if observeContext != nil {
		observeContext(ctx)
	}
	if onCall != nil {
		onCall(call)
	}
	if result != nil {
		return result(call)
	}
	return &types.ToolResult{Success: true, Output: "tool result", Data: dataFor(call)}, nil
}

func (t *resultSequenceTool) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.calls
}

func (t *resultSequenceTool) observedDeadlines() []time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]time.Time(nil), t.deadlines...)
}

func retrievalToolResponse(id, name, args string) mockResponse {
	return mockResponse{chunks: []types.StreamResponse{{
		ResponseType: types.ResponseTypeAnswer,
		ToolCalls: []types.LLMToolCall{{
			ID: id, Type: "function",
			Function: types.FunctionCall{Name: name, Arguments: args},
		}},
		Done: true, FinishReason: "tool_calls",
	}}}
}

func plainAnswerResponse(answer string) mockResponse {
	return mockResponse{chunks: []types.StreamResponse{{
		ResponseType: types.ResponseTypeAnswer,
		Content:      answer, Done: true, FinishReason: "stop",
	}}}
}

func newRetrievalTestEngine(t *testing.T, model *mockChat, clock *virtualClock) *AgentEngine {
	t.Helper()
	engine := newTestEngine(t, model, withMaxIterations(60))
	engine.toolRegistry = agenttools.NewToolRegistry()
	engine.now = clock.Now
	return engine
}

func terminalAnswerSnapshot(answers []event.AgentFinalAnswerData) (string, int) {
	var b strings.Builder
	done := 0
	for _, a := range answers {
		b.WriteString(a.Content)
		if a.Done {
			done++
		}
	}
	return b.String(), done
}

func TestRetrievalDirectoryThreePagesContinueThenStopAtCallLimit(t *testing.T) {
	model := &mockChat{}
	for i := 0; i < maxRetrievalToolCalls; i++ {
		model.responses = append(model.responses, retrievalToolResponse(
			"call-"+string(rune('a'+i)), "list_documents", `{"knowledge_base_id":"kb-1"}`))
	}
	model.responses = append(model.responses, plainAnswerResponse("partial directory summary"))

	clock := newVirtualClock()
	engine := newRetrievalTestEngine(t, model, clock)
	tool := newResultSequenceTool("list_documents", func(call int) map[string]any {
		return map[string]any{
			"display_type":      "document_info",
			"knowledge_base_id": "kb-1",
			"documents": []map[string]any{{
				"knowledge_id": "doc-" + string(rune('a'+call)),
				"title":        "Document " + string(rune('a'+call)),
			}},
			"total_docs": call + 1,
		}
	})
	engine.toolRegistry.RegisterTool(tool)

	var answers []event.AgentFinalAnswerData
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		answers = append(answers, evt.Data.(event.AgentFinalAnswerData))
		return nil
	})

	state, err := engine.executeLoop(context.Background(), &types.AgentState{}, "list all documents",
		emptyMessages(), nil, "sess", "msg")
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	require.Equal(t, maxRetrievalToolCalls, tool.count(),
		"directory pages with new identities continue past 12 and stop at the 24-call boundary")
	require.Equal(t, "partial directory summary", state.FinalAnswer)
	_, doneCount := terminalAnswerSnapshot(answers)
	require.Equal(t, 1, doneCount, "exactly one terminal answer event")
}

func TestRetrievalSynthesisGetsBoundedToolFreeWindow(t *testing.T) {
	model := &mockChat{}
	for i := 0; i < maxRetrievalToolCalls; i++ {
		model.responses = append(model.responses, retrievalToolResponse(
			"call-"+string(rune('a'+i)), "search_knowledge", `{"query":"topic"}`))
	}
	model.responses = append(model.responses, plainAnswerResponse("synthesized partial answer"))

	clock := newVirtualClock()
	engine := newRetrievalTestEngine(t, model, clock)
	engine.retrievalBudgets = retrievalBudgets{
		retrieve: 30 * time.Second, synthesis: 10 * time.Second, overall: 40 * time.Second,
	}
	tool := newResultSequenceTool("search_knowledge", func(call int) map[string]any {
		return map[string]any{
			"knowledge_base_id": "kb-1",
			"results": []map[string]any{{
				"chunk_id": "chunk-" + string(rune('a'+call)), "knowledge_id": "doc-1", "content": "body",
			}},
		}
	})
	engine.toolRegistry.RegisterTool(tool)

	state, err := engine.executeLoop(context.Background(), &types.AgentState{}, "question",
		emptyMessages(), nil, "sess", "msg")
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	require.Equal(t, "synthesized partial answer", state.FinalAnswer)
	require.Equal(t, maxRetrievalToolCalls, tool.calls,
		"no tool call was executed during the synthesis round")
	require.Equal(t, maxRetrievalToolCalls+1, model.callCount,
		"one tool-free synthesis request was made after retrieval stopped")

	lastOpts := model.opts[len(model.opts)-1]
	require.Empty(t, lastOpts.Tools)
	require.Equal(t, "none", lastOpts.ToolChoice)
}

func TestRetrievalFirstToolBatchStartsClockBeforeExecution(t *testing.T) {
	model := &mockChat{responses: []mockResponse{
		retrievalToolResponse("call-a", "search_knowledge", `{"query":"q"}`),
		plainAnswerResponse("answer"),
	}}
	clock := newVirtualClock()
	engine := newRetrievalTestEngine(t, model, clock)
	engine.retrievalBudgets = retrievalBudgets{
		retrieve: 5 * time.Second, synthesis: 5 * time.Second, overall: 10 * time.Second,
	}
	tool := newResultSequenceTool("search_knowledge", func(_ int) map[string]any {
		return map[string]any{"results": []map[string]any{{
			"chunk_id": "c-new", "knowledge_id": "d1", "content": "x",
		}}}
	})
	engine.toolRegistry.RegisterTool(tool)
	start := clock.Now()

	state, err := engine.executeLoop(context.Background(), &types.AgentState{}, "q",
		emptyMessages(), nil, "sess", "msg")
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	deadlines := tool.observedDeadlines()
	require.Len(t, deadlines, 1)
	require.Equal(t, start.Add(5*time.Second), deadlines[0],
		"the retrieval deadline is anchored before the first tool batch executes")
}

func TestRetrievalValidAnswerPreservedAtBoundary(t *testing.T) {
	model := &mockChat{responses: []mockResponse{
		retrievalToolResponse("call-a", "search_knowledge", `{"query":"q"}`),
		plainAnswerResponse("valid answer from evidence"),
	}}
	clock := newVirtualClock()
	engine := newRetrievalTestEngine(t, model, clock)
	engine.retrievalBudgets = retrievalBudgets{
		retrieve: 5 * time.Second, synthesis: 5 * time.Second, overall: 10 * time.Second,
	}
	tool := newResultSequenceTool("search_knowledge", func(_ int) map[string]any {
		return map[string]any{"results": []map[string]any{{
			"chunk_id": "c-1", "knowledge_id": "d1", "content": "evidence",
		}}}
	})
	tool.onCall = func(int) { clock.Advance(5 * time.Second) }
	engine.toolRegistry.RegisterTool(tool)

	state, err := engine.executeLoop(context.Background(), &types.AgentState{}, "q",
		emptyMessages(), nil, "sess", "msg")
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	require.Equal(t, "valid answer from evidence", state.FinalAnswer)
}

func TestRetrievalSynthesisRefusingToolsDoesNotExecuteThem(t *testing.T) {
	clock := newVirtualClock()
	engine := newRetrievalTestEngine(t, &mockChat{}, clock)
	engine.retrievalBudgets = retrievalBudgets{
		retrieve: 5 * time.Second, synthesis: 5 * time.Second, overall: 10 * time.Second,
	}
	tool := newResultSequenceTool("search_knowledge", func(call int) map[string]any {
		return map[string]any{"results": []map[string]any{{
			"chunk_id": "c-" + string(rune('a'+call)), "knowledge_id": "d1", "content": "body",
		}}}
	})
	tool.onCall = func(int) { clock.Advance(5 * time.Second) }
	engine.toolRegistry.RegisterTool(tool)

	model := &mockChat{responses: []mockResponse{
		retrievalToolResponse("call-a", "search_knowledge", `{"query":"q"}`),
		retrievalToolResponse("call-b", "search_knowledge", `{"query":"more"}`),
	}}
	engine.chatModel = model

	_, err := engine.executeLoop(context.Background(), &types.AgentState{}, "q",
		emptyMessages(), nil, "sess", "msg")
	require.ErrorIs(t, err, errRetrievalSynthesisRequestedTools)
	require.Equal(t, 1, tool.count(), "no tool may run once the synthesis phase began")
}

func TestRetrievalAccessDeniedFailsClosed(t *testing.T) {
	model := &mockChat{responses: []mockResponse{
		retrievalToolResponse("call-a", "search_knowledge", `{"query":"q"}`),
	}}
	clock := newVirtualClock()
	engine := newRetrievalTestEngine(t, model, clock)
	tool := newResultSequenceTool("search_knowledge", nil)
	tool.result = func(int) (*types.ToolResult, error) {
		return &types.ToolResult{Success: false, Error: "Knowledge access changed; tool output was withheld"},
			access.ErrForbidden
	}
	engine.toolRegistry.RegisterTool(tool)

	state, err := engine.executeLoop(context.Background(), &types.AgentState{}, "q",
		emptyMessages(), nil, "sess", "msg")
	require.Error(t, err)
	require.False(t, state.IsComplete)
	require.Equal(t, 1, model.callCount, "a denied source must not get a synthesis call")
}

func TestRetrievalCancelledParentSkipsSynthesis(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	model := &mockChat{responses: []mockResponse{
		retrievalToolResponse("call-a", "search_knowledge", `{"query":"q"}`),
	}}
	clock := newVirtualClock()
	engine := newRetrievalTestEngine(t, model, clock)
	tool := newResultSequenceTool("search_knowledge", func(_ int) map[string]any {
		return map[string]any{"results": []map[string]any{{
			"chunk_id": "c-1", "knowledge_id": "d1", "content": "body",
		}}}
	})
	tool.onCall = func(int) { cancel() }
	engine.toolRegistry.RegisterTool(tool)

	state, err := engine.executeLoop(ctx, &types.AgentState{}, "q",
		emptyMessages(), nil, "sess", "msg")
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, state.IsComplete)
	require.Equal(t, 1, model.callCount, "a cancelled parent must not start a synthesis call")
}

func TestRetrievalTwelveCallNoticeIsSentOnceAndKeepsTools(t *testing.T) {
	model := &mockChat{}
	for i := 0; i < retrievalSynthesisCalls+2; i++ {
		model.responses = append(model.responses, retrievalToolResponse(
			"call-"+string(rune('a'+i)), "search_knowledge", `{"query":"topic"}`))
	}
	model.responses = append(model.responses, plainAnswerResponse("answer after 14 calls"))

	clock := newVirtualClock()
	engine := newRetrievalTestEngine(t, model, clock)
	tool := newResultSequenceTool("search_knowledge", func(call int) map[string]any {
		return map[string]any{"results": []map[string]any{{
			"chunk_id": "chunk-" + string(rune('a'+call)), "knowledge_id": "doc-1", "content": "body",
		}}}
	})
	engine.toolRegistry.RegisterTool(tool)

	state, err := engine.executeLoop(context.Background(), &types.AgentState{}, "q",
		emptyMessages(), nil, "sess", "msg")
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	require.Equal(t, retrievalSynthesisCalls+2, tool.count(),
		"new evidence past 12 calls must keep executing retrieval tools")
	require.Equal(t, "answer after 14 calls", state.FinalAnswer)

	noticeRounds := 0
	for i, sent := range model.calls {
		if i == 0 {
			continue
		}
		last := sent[len(sent)-1]
		if strings.Contains(last.Content, "12 retrieval tool calls") {
			noticeRounds++
		}
	}
	require.Equal(t, 1, noticeRounds, "the 12-call convergence notice is sent exactly once")
	for i := 1; i < len(model.calls)-1; i++ {
		require.NotEmpty(t, model.opts[i].Tools, "call %d must still offer tools", i)
	}
}

func TestRetrievalVirtualClock180sEntersSynthesisOnly(t *testing.T) {
	model := &mockChat{responses: []mockResponse{
		retrievalToolResponse("call-a", "search_knowledge", `{"query":"q"}`),
		retrievalToolResponse("call-b", "search_knowledge", `{"query":"q2"}`),
	}}
	clock := newVirtualClock()
	engine := newRetrievalTestEngine(t, model, clock)
	tool := newResultSequenceTool("search_knowledge", func(call int) map[string]any {
		return map[string]any{"results": []map[string]any{{
			"chunk_id": "chunk-" + string(rune('a'+call)), "knowledge_id": "doc-1", "content": "body",
		}}}
	})
	// Simulate a slow first retrieval batch that pushes virtual time to 180s.
	tool.onCall = func(call int) {
		if call == 0 {
			clock.Advance(retrievalTurnBudget)
		}
	}
	engine.toolRegistry.RegisterTool(tool)
	model.responses[1] = plainAnswerResponse("partial answer at 180s")
	model.callCount = 0

	state, err := engine.executeLoop(context.Background(), &types.AgentState{}, "q",
		emptyMessages(), nil, "sess", "msg")
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	require.Equal(t, 1, tool.count(), "no new retrieval batch runs after the 180s retrieval window")
	require.Equal(t, "partial answer at 180s", state.FinalAnswer)
	require.Equal(t, 2, model.callCount, "one retrieval round plus one bounded synthesis")
	last := model.opts[1]
	require.Empty(t, last.Tools)
	require.Equal(t, "none", last.ToolChoice)
	require.Contains(t, model.calls[1][len(model.calls[1])-1].Content, "retrieval time window")
}

func TestRetrievalExternalToolBatchDisablesDetectorButKeepsParentDeadline(t *testing.T) {
	model := &mockChat{responses: []mockResponse{
		// A mixed batch containing an external MCP call opts the detector out.
		{chunks: []types.StreamResponse{{
			ResponseType: types.ResponseTypeAnswer,
			ToolCalls: []types.LLMToolCall{{
				ID: "call-a", Type: "function",
				Function: types.FunctionCall{
					Name:      "call_mcp_tool",
					Arguments: `{"server_id":"s","tool_name":"t","arguments":{}}`,
				},
			}},
			Done: true, FinishReason: "tool_calls",
		}}},
		plainAnswerResponse("external answer"),
	}}
	clock := newVirtualClock()
	engine := newRetrievalTestEngine(t, model, clock)
	tool := newResultSequenceTool("call_mcp_tool", func(int) map[string]any { return map[string]any{} })
	engine.toolRegistry.RegisterTool(tool)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	parentDeadline, _ := ctx.Deadline()
	_, err := engine.executeLoop(ctx, &types.AgentState{}, "q",
		emptyMessages(), nil, "sess", "msg")
	require.NoError(t, err)
	deadlines := tool.observedDeadlines()
	require.Len(t, deadlines, 1)
	require.False(t, deadlines[0].After(parentDeadline),
		"external MCP execution must not outlive the caller deadline")
	require.True(t, deadlines[0].Equal(parentDeadline) || deadlines[0].Before(parentDeadline))
}

// A streamed partial answer that ends because retrieval hit its hard boundary
// must be validated before it is promoted to a completed answer; a truncated
// synthesis is reported as truncated, never as a complete answer.
func TestRetrievalSynthesisTruncatedMarkedNotComplete(t *testing.T) {
	model := &mockChat{responses: []mockResponse{
		retrievalToolResponse("call-a", "search_knowledge", `{"query":"q"}`),
		{chunks: []types.StreamResponse{
			{ResponseType: types.ResponseTypeAnswer, Content: "partial synth", Done: true, FinishReason: "length"},
		}},
	}}
	clock := newVirtualClock()
	engine := newRetrievalTestEngine(t, model, clock)
	tool := newResultSequenceTool("search_knowledge", func(_ int) map[string]any {
		return map[string]any{"results": []map[string]any{{
			"chunk_id": "c-1", "knowledge_id": "d1", "content": "body",
		}}}
	})
	tool.onCall = func(int) { clock.Advance(retrievalTurnBudget) }
	engine.toolRegistry.RegisterTool(tool)

	var answers []event.AgentFinalAnswerData
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		answers = append(answers, evt.Data.(event.AgentFinalAnswerData))
		return nil
	})

	state, err := engine.executeLoop(context.Background(), &types.AgentState{}, "q",
		emptyMessages(), nil, "sess", "msg")
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	_, done := terminalAnswerSnapshot(answers)
	require.Equal(t, 1, done)
	require.True(t, answers[len(answers)-1].Truncated,
		"a completion-cap synthesis must surface as truncated, not as a complete answer")
}

// When max iterations end a retrieval turn, the bounded synthesis runs once:
// never a second handleMaxIterations synthesis on top of it.
func TestRetrievalMaxIterationsSynthesizesOnce(t *testing.T) {
	model := &mockChat{responses: []mockResponse{
		retrievalToolResponse("call-a", "search_knowledge", `{"query":"q"}`),
		plainAnswerResponse("max-iteration answer"),
	}}
	clock := newVirtualClock()
	engine := newRetrievalTestEngine(t, model, clock)
	engine.config.MaxIterations = 1
	tool := newResultSequenceTool("search_knowledge", func(_ int) map[string]any {
		return map[string]any{"results": []map[string]any{{
			"chunk_id": "c-1", "knowledge_id": "d1", "content": "body",
		}}}
	})
	engine.toolRegistry.RegisterTool(tool)

	state, err := engine.executeLoop(context.Background(), &types.AgentState{}, "q",
		emptyMessages(), nil, "sess", "msg")
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	require.Equal(t, "max-iteration answer", state.FinalAnswer)
	require.Equal(t, 2, model.callCount,
		"one retrieval round plus exactly one synthesis request, not two")
}

// A synthesis round that still asks for tools is refused without executing
// them, and the turn ends with a bounded fallback rather than another round.
func TestRetrievalSynthesisToolRequestEndsTurnWithoutDispatch(t *testing.T) {
	model := &mockChat{responses: []mockResponse{
		retrievalToolResponse("call-a", "search_knowledge", `{"query":"q"}`),
		retrievalToolResponse("call-b", "search_knowledge", `{"query":"again"}`),
	}}
	clock := newVirtualClock()
	engine := newRetrievalTestEngine(t, model, clock)
	tool := newResultSequenceTool("search_knowledge", func(call int) map[string]any {
		return map[string]any{"results": []map[string]any{{
			"chunk_id": "c-" + string(rune('a'+call)), "knowledge_id": "d1", "content": "body",
		}}}
	})
	tool.onCall = func(int) { clock.Advance(retrievalTurnBudget) }
	engine.toolRegistry.RegisterTool(tool)

	_, err := engine.executeLoop(context.Background(), &types.AgentState{}, "q",
		emptyMessages(), nil, "sess", "msg")
	require.ErrorIs(t, err, errRetrievalSynthesisRequestedTools)
	require.Equal(t, 1, tool.count())
}

// A valid answer the model completes on the boundary-crossing round must be
// kept as-is: the post-round budget check must not overwrite it with a
// retrieval-budget message or start a second synthesis.
func TestRetrievalNaturalAnswerOnBoundaryRoundIsNotOverwritten(t *testing.T) {
	model := &mockChat{responses: []mockResponse{
		retrievalToolResponse("call-a", "search_knowledge", `{"query":"q"}`),
		plainAnswerResponse("valid answer at the boundary"),
	}}
	clock := newVirtualClock()
	engine := newRetrievalTestEngine(t, model, clock)
	engine.retrievalBudgets = retrievalBudgets{
		retrieve: 5 * time.Second, synthesis: 5 * time.Second, overall: 10 * time.Second,
	}
	tool := newResultSequenceTool("search_knowledge", func(_ int) map[string]any {
		return map[string]any{"results": []map[string]any{{
			"chunk_id": "c-1", "knowledge_id": "d1", "content": "evidence",
		}}}
	})
	// The retrieval batch crosses the 5s retrieval window; the next round's
	// natural answer (round 2) runs under a round context whose deadline is
	// already at the boundary, so the model still answers in time because the
	// mock returns instantly while virtual time does not advance.
	tool.onCall = func(int) { clock.Advance(5 * time.Second) }
	engine.toolRegistry.RegisterTool(tool)

	var answers []event.AgentFinalAnswerData
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		answers = append(answers, evt.Data.(event.AgentFinalAnswerData))
		return nil
	})

	state, err := engine.executeLoop(context.Background(), &types.AgentState{}, "q",
		emptyMessages(), nil, "sess", "msg")
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	require.Equal(t, "valid answer at the boundary", state.FinalAnswer)
	text, done := terminalAnswerSnapshot(answers)
	require.Equal(t, 1, done)
	require.Equal(t, "valid answer at the boundary", text)
}

// fakeListKnowledgeService backs the real ListDocumentsTool with a small
// deterministic catalogue so the detector consumes the actual Data shape.
type fakeListKnowledgeService struct {
	interfaces.KnowledgeService
	byKB map[string][]*types.Knowledge
	byID map[string]*types.Knowledge
}

func (f *fakeListKnowledgeService) ListPagedKnowledgeByKnowledgeBaseID(
	_ context.Context, kbID string, page *types.Pagination, _ types.KnowledgeListFilter,
) (*types.PageResult, error) {
	all := f.byKB[kbID]
	start := (page.Page - 1) * page.PageSize
	end := start + page.PageSize
	if start > len(all) {
		start = len(all)
	}
	if end > len(all) {
		end = len(all)
	}
	return &types.PageResult{Data: all[start:end], Total: int64(len(all))}, nil
}

func (f *fakeListKnowledgeService) GetKnowledgeBatch(
	_ context.Context, _ uint64, ids []string,
) ([]*types.Knowledge, error) {
	var out []*types.Knowledge
	for _, id := range ids {
		if k := f.byID[id]; k != nil {
			out = append(out, k)
		}
	}
	return out, nil
}

func TestListDocumentsRealToolResultCountsAsProgress(t *testing.T) {
	updated := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	var docs []*types.Knowledge
	for i := 0; i < 6; i++ {
		docs = append(docs, &types.Knowledge{
			ID: "doc-" + string(rune('a'+i)), KnowledgeBaseID: "kb-1", TenantID: 7,
			Title: "Doc " + string(rune('a'+i)), FileType: "md",
			ParseStatus: "completed", UpdatedAt: updated,
		})
	}
	byID := map[string]*types.Knowledge{}
	for _, d := range docs {
		byID[d.ID] = d
	}
	svc := &fakeListKnowledgeService{byKB: map[string][]*types.Knowledge{"kb-1": docs}, byID: byID}
	tool := agenttools.NewListDocumentsTool(svc, types.SearchTargets{{
		Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-1", TenantID: 7,
	}})

	var progress retrievalProgress
	now := time.Now()
	progress.beginRound([]types.LLMToolCall{{
		ID:       "a",
		Function: types.FunctionCall{Name: "list_documents"},
	}},
		now,
		time.Time{})
	for page := 1; page <= 3; page++ {
		args, _ := json.Marshal(map[string]any{"knowledge_base_id": "kb-1", "page": page, "page_size": 2})
		res, err := tool.Execute(context.Background(), args)
		require.NoError(t, err)
		require.True(t, res.Success)
		progress.observe([]types.ToolCall{{ID: "p" + string(rune('0'+page)), Name: "list_documents", Result: res}}, now)
		require.False(t, progress.exhausted(now), "real directory page %d is progress", page)
	}
	require.Zero(t, progress.noEvidence)
}

// An external MCP call made after retrieval already started must still be
// bounded by the current round's retrieval deadline and the caller deadline.
func TestRetrievalExternalToolAfterRetrievalStillBounded(t *testing.T) {
	model := &mockChat{responses: []mockResponse{
		retrievalToolResponse("call-a", "search_knowledge", `{"query":"q"}`),
		retrievalToolResponse("call-b", "call_mcp_tool", `{"server_id":"s","tool_name":"t","arguments":{}}`),
		plainAnswerResponse("done"),
	}}
	clock := newVirtualClock()
	engine := newRetrievalTestEngine(t, model, clock)
	search := newResultSequenceTool("search_knowledge", func(_ int) map[string]any {
		return map[string]any{"results": []map[string]any{{
			"chunk_id": "c-1", "knowledge_id": "d1", "content": "body",
		}}}
	})
	search.onCall = func(int) { clock.Advance(2 * time.Second) }
	mcp := newResultSequenceTool("call_mcp_tool", func(int) map[string]any { return map[string]any{} })
	engine.toolRegistry.RegisterTool(search)
	engine.toolRegistry.RegisterTool(mcp)

	start := clock.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	parentDeadline, _ := ctx.Deadline()

	state, err := engine.executeLoop(ctx, &types.AgentState{}, "q",
		emptyMessages(), nil, "sess", "msg")
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	deadlines := mcp.observedDeadlines()
	require.Len(t, deadlines, 1)
	roundDeadline := start.Add(retrievalTurnBudget)
	if roundDeadline.After(parentDeadline) {
		roundDeadline = parentDeadline
	}
	require.False(t, deadlines[0].After(roundDeadline),
		"an external MCP call after retrieval started must not outlive the current round deadline")
}

// A retrieval-bounded synthesis whose provider stream breaks after partial
// text must not emit a successful terminal marker or be reported as complete.
func TestRetrievalSynthesisStreamErrorAfterPartialDoesNotEmitDone(t *testing.T) {
	model := &mockChat{responses: []mockResponse{
		retrievalToolResponse("call-a", "search_knowledge", `{"query":"q"}`),
		{chunks: []types.StreamResponse{
			{ResponseType: types.ResponseTypeAnswer, Content: "partial synthesis text", Done: false},
			{
				ResponseType: types.ResponseTypeError,
				Content:      "provider stream broke",
				Done:         true,
				FinishReason: types.FinishReasonIncomplete,
			},
		}},
	}}
	clock := newVirtualClock()
	engine := newRetrievalTestEngine(t, model, clock)
	tool := newResultSequenceTool("search_knowledge", func(_ int) map[string]any {
		return map[string]any{"results": []map[string]any{{
			"chunk_id": "c-1", "knowledge_id": "d1", "content": "body",
		}}}
	})
	tool.onCall = func(int) { clock.Advance(retrievalTurnBudget) }
	engine.toolRegistry.RegisterTool(tool)

	var answers []event.AgentFinalAnswerData
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		answers = append(answers, evt.Data.(event.AgentFinalAnswerData))
		return nil
	})

	state, err := engine.executeLoop(context.Background(), &types.AgentState{}, "q",
		emptyMessages(), nil, "sess", "msg")
	require.Error(t, err)
	require.False(t, state.IsComplete)
	_, done := terminalAnswerSnapshot(answers)
	require.Zero(t, done, "a broken synthesis stream must never emit a terminal Done marker")
}

// advancingAnswerChat advances the virtual clock while streaming a natural
// answer, modeling a model round whose answer completes exactly as the
// retrieval window expires. The completed natural answer must be preserved
// and no forced synthesis call may follow.
type advancingAnswerChat struct {
	*mockChat
	clock      *virtualClock
	onCall     func(call int)
	callNumber int
	syncMu     sync.Mutex
}

func (m *advancingAnswerChat) ChatStream(
	ctx context.Context,
	messages []chat.Message,
	opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	m.syncMu.Lock()
	call := m.callNumber
	m.callNumber++
	m.syncMu.Unlock()
	if m.onCall != nil {
		m.onCall(call)
	}
	return m.mockChat.ChatStream(ctx, messages, opts)
}

// A natural answer that completes as the boundary is crossed must be kept:
// it is a finished answer, not a reason to start a forced tool-free synthesis.
func TestNaturalAnswerCompletedAtBoundaryIsPreservedWithoutForcedSynthesis(t *testing.T) {
	clock := newVirtualClock()
	inner := &mockChat{responses: []mockResponse{
		retrievalToolResponse("call-a", "search_knowledge", `{"query":"q"}`),
		plainAnswerResponse("natural completed answer"),
	}}
	model := &advancingAnswerChat{mockChat: inner, clock: clock}
	engine := newRetrievalTestEngine(t, inner, clock)
	engine.chatModel = model
	engine.retrievalBudgets = retrievalBudgets{
		retrieve: 5 * time.Second, synthesis: 5 * time.Second, overall: 10 * time.Second,
	}
	tool := newResultSequenceTool("search_knowledge", func(_ int) map[string]any {
		return map[string]any{"results": []map[string]any{{
			"chunk_id": "c-1", "knowledge_id": "d1", "content": "evidence",
		}}}
	})
	engine.toolRegistry.RegisterTool(tool)
	model.onCall = func(call int) {
		if call == 1 { // the natural-answer round completes at the boundary
			clock.Advance(5 * time.Second)
		}
	}

	var answers []event.AgentFinalAnswerData
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		answers = append(answers, evt.Data.(event.AgentFinalAnswerData))
		return nil
	})

	state, err := engine.executeLoop(context.Background(), &types.AgentState{}, "q",
		emptyMessages(), nil, "sess", "msg")
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	require.Equal(t, "natural completed answer", state.FinalAnswer)
	require.Equal(t, 2, inner.callCount,
		"a naturally completed answer must not trigger a forced synthesis round")
	text, done := terminalAnswerSnapshot(answers)
	require.Equal(t, 1, done)
	require.Equal(t, "natural completed answer", text)
}

// A parallel batch issued below the 24-call boundary may cross it; every call
// in that completed batch must keep its provider tool-call/tool-result pairing
// in the transcript handed to synthesis.
func TestRetrievalParallelBatchAcrossCallLimitKeepsPairing(t *testing.T) {
	model := &mockChat{}
	var expectedIDs []string
	// 6 batches of 3 (18), then a batch of 4 (22), then a batch of 3 (25).
	batchSizes := []int{3, 3, 3, 3, 3, 3, 4, 3}
	for b, n := range batchSizes {
		calls := make([]types.LLMToolCall, n)
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("call-%d-%d", b, i)
			expectedIDs = append(expectedIDs, id)
			calls[i] = types.LLMToolCall{
				ID: id, Type: "function",
				Function: types.FunctionCall{
					Name: "search_knowledge",
					Arguments: fmt.Sprintf(`{"query":"q%d-%d"}`,
						b,
						i),
				},
			}
		}
		model.responses = append(model.responses, mockResponse{chunks: []types.StreamResponse{{
			ResponseType: types.ResponseTypeAnswer, ToolCalls: calls, Done: true, FinishReason: "tool_calls",
		}}})
	}
	model.responses = append(model.responses, plainAnswerResponse("bounded synthesis answer"))

	clock := newVirtualClock()
	engine := newRetrievalTestEngine(t, model, clock)
	engine.config.ParallelToolCalls = true
	tool := newResultSequenceTool("search_knowledge", func(call int) map[string]any {
		return map[string]any{"results": []map[string]any{{
			"chunk_id": fmt.Sprintf("c-%d", call), "knowledge_id": "d1", "content": "body",
		}}}
	})
	engine.toolRegistry.RegisterTool(tool)

	state, err := engine.executeLoop(context.Background(), &types.AgentState{}, "q",
		emptyMessages(), nil, "sess", "msg")
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	require.Equal(t, 25, tool.count(), "the completed parallel batch crosses the 24-call boundary")
	require.Equal(t, "bounded synthesis answer", state.FinalAnswer)
	require.Equal(t, len(batchSizes)+1, model.callCount, "one synthesis call after the final retrieval batch")

	// The synthesis request must carry the exact 1:1 multiset of assistant
	// tool_calls and tool results: every issued ID paired once, no extras,
	// no duplicates and no missing half of a pair.
	synthesisRequest := model.calls[len(model.calls)-1]
	wantMultiset := map[string]int{}
	for _, id := range expectedIDs {
		wantMultiset[id]++
	}
	require.Len(t, wantMultiset, 25)
	assistantCalls := map[string]int{}
	toolResults := map[string]int{}
	for _, msg := range synthesisRequest {
		switch msg.Role {
		case "assistant":
			for _, call := range msg.ToolCalls {
				assistantCalls[call.ID]++
			}
		case "tool":
			toolResults[msg.ToolCallID]++
		}
	}
	require.Equal(t, wantMultiset, assistantCalls,
		"the synthesis transcript preserves every issued assistant tool_call exactly once")
	require.Equal(t, wantMultiset, toolResults,
		"every assistant tool_call has exactly one matching tool result and no orphan results")
	for id, count := range assistantCalls {
		require.Equal(t, 1, count, "duplicate assistant tool_call id %s", id)
		require.Equal(t, assistantCalls[id], toolResults[id], "tool call/result count mismatch for %s", id)
	}
}

// 195 synthetic documents listed through the real ListDocumentsTool across
// the real AgentEngine budget state machine: every document identity must be
// returned before the engine synthesizes, and no call/data is fabricated.
// This is a memory-fake KnowledgeService synthesis contract test; it is not
// production 195-document retrieval.
func TestListDocuments195DocumentsThroughAgentEngine(t *testing.T) {
	updated := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	docs := make([]*types.Knowledge, 0, 195)
	byID := map[string]*types.Knowledge{}
	for i := 0; i < 195; i++ {
		id := fmt.Sprintf("doc-%03d", i)
		doc := &types.Knowledge{
			ID: id, KnowledgeBaseID: "kb-1", TenantID: 7,
			Title: fmt.Sprintf("Document %03d", i), FileType: "md",
			ParseStatus: "completed", UpdatedAt: updated,
		}
		docs = append(docs, doc)
		byID[id] = doc
	}
	svc := &fakeListKnowledgeService{byKB: map[string][]*types.Knowledge{"kb-1": docs}, byID: byID}
	listTool := agenttools.NewListDocumentsTool(svc, types.SearchTargets{{
		Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-1", TenantID: 7,
	}})

	// page_size=15 needs 13 pages, crossing the 12-call convergence notice
	// threshold without being stopped early; all 195 identities are covered.
	const pageSize = 15
	pages := (len(docs) + pageSize - 1) / pageSize
	require.Greater(t, pages, retrievalSynthesisCalls,
		"the directory test must cross the 12-call notice threshold")
	model := &mockChat{}
	for page := 1; page <= pages; page++ {
		model.responses = append(model.responses,
			retrievalToolResponse(fmt.Sprintf("page-%d", page), "list_documents",
				fmt.Sprintf(`{"knowledge_base_id":"kb-1","page":%d,"page_size":%d}`, page, pageSize)))
	}
	model.responses = append(model.responses, plainAnswerResponse("195 documents enumerated"))

	clock := newVirtualClock()
	engine := newRetrievalTestEngine(t, model, clock)
	engine.toolRegistry.RegisterTool(listTool)

	var toolOutputs []string
	engine.eventBus.On(event.EventAgentToolResult, func(_ context.Context, evt event.Event) error {
		data := evt.Data.(event.AgentToolResultData)
		if data.ToolName == "list_documents" && data.Success {
			toolOutputs = append(toolOutputs, fmt.Sprint(data.Data["documents"]))
		}
		return nil
	})

	state, err := engine.executeLoop(context.Background(), &types.AgentState{}, "list everything",
		emptyMessages(), nil, "sess", "msg")
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	require.Equal(t, "195 documents enumerated", state.FinalAnswer)
	require.Equal(t, pages, len(toolOutputs), "every directory page must execute through the engine")
	require.Equal(t, 13, pages)
	noticeRounds := 0
	for i, sent := range model.calls {
		if i == 0 {
			continue
		}
		if strings.Contains(sent[len(sent)-1].Content, "12 retrieval tool calls") {
			noticeRounds++
		}
	}
	require.Equal(t, 1, noticeRounds,
		"crossing 12 list_documents calls appends the convergence notice once without stopping the remaining pages")

	seen := map[string]bool{}
	for _, output := range toolOutputs {
		for _, doc := range docs {
			if strings.Contains(output, doc.ID) {
				seen[doc.ID] = true
			}
		}
	}
	var missing []string
	for _, doc := range docs {
		if !seen[doc.ID] {
			missing = append(missing, doc.ID)
		}
	}
	require.Empty(t, missing, "all 195 document identities must be covered; missing=%v", missing)
	require.Len(t, seen, 195)
}

// startedMCPHandler wraps a blocking MCP tool handler with barriers: started is
// closed when the handler actually runs, serverCtxErr receives the server-side
// request context error after cancellation, and done closes when the handler
// returns.
type startedMCPHandler struct {
	started      chan struct{}
	serverCtxErr chan error
	done         chan struct{}
	deadline     chan time.Time
	once         sync.Once
}

func newStartedMCPHandler() *startedMCPHandler {
	return &startedMCPHandler{
		started:      make(chan struct{}),
		serverCtxErr: make(chan error, 4),
		done:         make(chan struct{}),
		deadline:     make(chan time.Time, 1),
	}
}

func (h *startedMCPHandler) wrap(
	attempts *atomic.Int32, failSecond bool,
) func(context.Context, sdkmcp.CallToolRequest) (*sdkmcp.CallToolResult, error) {
	return func(ctx context.Context, _ sdkmcp.CallToolRequest) (*sdkmcp.CallToolResult, error) {
		n := attempts.Add(1)
		h.once.Do(func() { close(h.started) })
		if d, ok := ctx.Deadline(); ok {
			select {
			case h.deadline <- d:
			default:
			}
		}
		if n > 1 && failSecond {
			return sdkmcp.NewToolResultText("unexpected retry"), nil
		}
		<-ctx.Done()
		h.serverCtxErr <- ctx.Err()
		return nil, ctx.Err()
	}
}

func requireStartedBarrier(t *testing.T, h *startedMCPHandler) {
	t.Helper()
	select {
	case <-h.started:
	case <-time.After(3 * time.Second):
		t.Fatal("started barrier not reached: the MCP server handler never ran")
	}
}

func requireServerCtxCanceled(t *testing.T, h *startedMCPHandler) error {
	t.Helper()
	select {
	case err := <-h.serverCtxErr:
		require.Error(t, err, "server-side MCP request context must be canceled")
		return err
	case <-time.After(3 * time.Second):
		t.Fatal("server-side MCP request context was not canceled")
		return nil
	}
}

// The real MCPTool transport must respect the caller/round parent deadline,
// not just its own default 60s window. A configured longer service timeout
// must not outlive a shorter parent deadline either.
func TestRealMCPToolRespectsShorterParentDeadline(t *testing.T) {
	utils.SetSSRFWhitelistFromRaw("127.0.0.1")
	t.Cleanup(utils.ResetSSRFWhitelistForTest)
	var attempts atomic.Int32
	handler := newStartedMCPHandler()
	server := sdkserver.NewMCPServer("slow-mcp", "1", sdkserver.WithToolCapabilities(false))
	server.AddTool(sdkmcp.NewTool("slow_tool", sdkmcp.WithString("id", sdkmcp.Required())),
		handler.wrap(&attempts, false))
	httpServer := httptest.NewServer(sdkserver.NewStreamableHTTPServer(server, sdkserver.WithStateLess(true)))
	defer httpServer.Close()
	manager := internalmcp.NewMCPManager(nil)
	defer manager.Shutdown()
	ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(7))
	service := &types.MCPService{
		ID: "slow-mcp", TenantID: 7, Name: "SlowMCP", Enabled: true,
		URL: &httpServer.URL, TransportType: types.MCPTransportHTTPStreamable,
		AdvancedConfig: &types.MCPAdvancedConfig{Timeout: 300},
	}
	registry := agenttools.NewToolRegistry()
	_, err := agenttools.RegisterMCPTools(ctx, registry, []*types.MCPService{service}, manager, nil, 0, nil, nil)
	require.NoError(t, err)
	engine := newTestEngine(t, &mockChat{})
	engine.toolRegistry = registry

	raw, err := json.Marshal(map[string]any{"mode": "describe", "server_id": "slow-mcp", "tool_name": "slow_tool"})
	require.NoError(t, err)
	describeResult, err := registry.ExecuteTool(ctx, agenttools.ToolDiscoverMCPTools, raw)
	require.NoError(t, err)
	require.True(t, describeResult.Success, describeResult.Error)
	var described struct {
		ToolRef string `json:"tool_ref"`
	}
	require.NoError(t, json.Unmarshal([]byte(describeResult.Output), &described))
	callArgs, _ := json.Marshal(map[string]any{"tool_ref": described.ToolRef, "arguments": map[string]any{"id": "x"}})

	parent, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	result := engine.runToolCall(parent,
		types.LLMToolCall{ID: "call-slow", Function: types.FunctionCall{
			Name: agenttools.ToolCallMCPTool, Arguments: string(callArgs),
		}}, 0, 1, 1, "session", "message")
	elapsed := time.Since(start)
	require.NotNil(t, result.Result)
	require.False(t, result.Result.Success, "a timed-out MCP call must fail")
	requireStartedBarrier(t, handler)
	require.EqualValues(t, 1, attempts.Load(),
		"the MCP handler must have been dispatched exactly once")
	require.Error(t, requireServerCtxCanceled(t, handler))
	require.GreaterOrEqual(t, elapsed, 200*time.Millisecond,
		"the call waited for the parent deadline before failing")
	require.Less(t, elapsed, 3*time.Second,
		"a 300ms parent deadline must not wait for the 300s service timeout or 60s default")
}

// Cancellation after dispatch must not retry an unknown MCP tool outcome.
func TestRealMCPToolCancelAfterDispatchDoesNotRetry(t *testing.T) {
	utils.SetSSRFWhitelistFromRaw("127.0.0.1")
	t.Cleanup(utils.ResetSSRFWhitelistForTest)
	var attempts atomic.Int32
	handler := newStartedMCPHandler()
	server := sdkserver.NewMCPServer("cancel-mcp", "1", sdkserver.WithToolCapabilities(false))
	server.AddTool(sdkmcp.NewTool("cancel_tool", sdkmcp.WithString("id", sdkmcp.Required())),
		handler.wrap(&attempts, true))
	httpServer := httptest.NewServer(sdkserver.NewStreamableHTTPServer(server, sdkserver.WithStateLess(true)))
	defer httpServer.Close()
	manager := internalmcp.NewMCPManager(nil)
	defer manager.Shutdown()
	ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(7))
	service := &types.MCPService{
		ID: "cancel-mcp", TenantID: 7, Name: "CancelMCP", Enabled: true,
		URL: &httpServer.URL, TransportType: types.MCPTransportHTTPStreamable,
	}
	registry := agenttools.NewToolRegistry()
	_, err := agenttools.RegisterMCPTools(ctx, registry, []*types.MCPService{service}, manager, nil, 0, nil, nil)
	require.NoError(t, err)
	engine := newTestEngine(t, &mockChat{})
	engine.toolRegistry = registry

	raw, _ := json.Marshal(map[string]any{"mode": "describe", "server_id": "cancel-mcp", "tool_name": "cancel_tool"})
	describeResult, err := registry.ExecuteTool(ctx, agenttools.ToolDiscoverMCPTools, raw)
	require.NoError(t, err)
	require.True(t, describeResult.Success, describeResult.Error)
	var described struct {
		ToolRef string `json:"tool_ref"`
	}
	require.NoError(t, json.Unmarshal([]byte(describeResult.Output), &described))
	callArgs, _ := json.Marshal(map[string]any{"tool_ref": described.ToolRef, "arguments": map[string]any{"id": "y"}})

	parent, cancel := context.WithCancel(ctx)
	defer cancel()
	start := time.Now()
	resultCh := make(chan types.ToolCall, 1)
	go func() {
		resultCh <- engine.runToolCall(parent,
			types.LLMToolCall{ID: "call-cancel", Function: types.FunctionCall{
				Name: agenttools.ToolCallMCPTool, Arguments: string(callArgs),
			}}, 0, 1, 1, "session", "message")
	}()
	requireStartedBarrier(t, handler)
	cancel()
	var result types.ToolCall
	select {
	case result = <-resultCh:
	case <-time.After(3 * time.Second):
		t.Fatal("runToolCall did not return after cancel")
	}
	require.NotNil(t, result.Result)
	require.False(t, result.Result.Success)
	require.Error(t, requireServerCtxCanceled(t, handler))
	require.Less(t, time.Since(start), 3*time.Second,
		"cancellation must end the call promptly, not wait for the 60s default")
	// The call has fully returned and the server handler has observed
	// cancellation. Reconfirm after a short settle window that no retry was
	// dispatched for the unknown outcome.
	time.Sleep(100 * time.Millisecond)
	require.EqualValues(t, 1, attempts.Load(), "a cancelled MCP call must not retry an unknown outcome")
}

// First real MCPTool call issued after retrieval has already started must
// inherit the current retrieval round deadline, not the 60s tool default or
// the 300s service timeout.
func TestRealMCPToolAfterRetrievalInheritsRoundDeadline(t *testing.T) {
	utils.SetSSRFWhitelistFromRaw("127.0.0.1")
	t.Cleanup(utils.ResetSSRFWhitelistForTest)
	var attempts atomic.Int32
	handler := newStartedMCPHandler()
	server := sdkserver.NewMCPServer("round-mcp", "1", sdkserver.WithToolCapabilities(false))
	server.AddTool(sdkmcp.NewTool("round_tool", sdkmcp.WithString("id", sdkmcp.Required())),
		handler.wrap(&attempts, false))
	httpServer := httptest.NewServer(sdkserver.NewStreamableHTTPServer(server, sdkserver.WithStateLess(true)))
	defer httpServer.Close()
	manager := internalmcp.NewMCPManager(nil)
	defer manager.Shutdown()
	ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(7))
	service := &types.MCPService{
		ID: "round-mcp", TenantID: 7, Name: "RoundMCP", Enabled: true,
		URL: &httpServer.URL, TransportType: types.MCPTransportHTTPStreamable,
		AdvancedConfig: &types.MCPAdvancedConfig{Timeout: 300},
	}
	registry := agenttools.NewToolRegistry()
	_, err := agenttools.RegisterMCPTools(ctx, registry, []*types.MCPService{service}, manager, nil, 0, nil, nil)
	require.NoError(t, err)
	raw, _ := json.Marshal(map[string]any{"mode": "describe", "server_id": "round-mcp", "tool_name": "round_tool"})
	describeResult, err := registry.ExecuteTool(ctx, agenttools.ToolDiscoverMCPTools, raw)
	require.NoError(t, err)
	require.True(t, describeResult.Success, describeResult.Error)
	var described struct {
		ToolRef string `json:"tool_ref"`
	}
	require.NoError(t, json.Unmarshal([]byte(describeResult.Output), &described))
	callArgs, _ := json.Marshal(map[string]any{"tool_ref": described.ToolRef, "arguments": map[string]any{"id": "z"}})

	// Round 1 starts retrieval. Round 2 is the first real MCPTool and must be
	// bounded by the retrieval deadline created at the top of that round.
	clock := newVirtualClock()
	model := &mockChat{responses: []mockResponse{
		retrievalToolResponse("call-search", "search_knowledge", `{"query":"q"}`),
		retrievalToolResponse("call-mcp", "call_mcp_tool", string(callArgs)),
		plainAnswerResponse("bounded answer after mcp deadline"),
	}}
	engine := newTestEngine(t, model, withMaxIterations(60))
	engine.toolRegistry = registry
	engine.now = clock.Now
	engine.retrievalBudgets = retrievalBudgets{
		retrieve: 700 * time.Millisecond, synthesis: 2 * time.Second, overall: 10 * time.Second,
	}
	search := newResultSequenceTool("search_knowledge", func(_ int) map[string]any {
		return map[string]any{"results": []map[string]any{{
			"chunk_id": "c-1", "knowledge_id": "d1", "content": "body",
		}}}
	})
	engine.toolRegistry.RegisterTool(search)

	startedAt := time.Now()
	state, runErr := engine.executeLoop(ctx, &types.AgentState{}, "q", emptyMessages(), nil, "sess", "msg")
	elapsed := time.Since(startedAt)
	require.NoError(t, runErr)
	require.True(t, state.IsComplete)
	require.Equal(t, "bounded answer after mcp deadline", state.FinalAnswer)
	requireStartedBarrier(t, handler)
	require.EqualValues(t, 1, attempts.Load())
	require.Error(t, requireServerCtxCanceled(t, handler))
	require.GreaterOrEqual(t, elapsed, 500*time.Millisecond,
		"the MCP call must be canceled by the retrieval deadline")
	require.Less(t, elapsed, 3*time.Second,
		"the MCP call must not outlive the retrieval deadline for the 60s default or 300s service timeout")
	// A client deadline is not transmitted as an HTTP header, so the
	// server-side proof is cancellation of its request context together with
	// elapsed time bounded by the retrieval window (not the 60s/300s tool
	// defaults). The handler deadline channel may be empty for that reason.
	select {
	case deadline := <-handler.deadline:
		require.False(t, deadline.IsZero())
	default:
	}
}

// racingApprovalGate approves a tool call only after its wait context is
// canceled, modeling an approval racing with the parent/retrieval deadline.
type racingApprovalGate struct {
	waitedCtxErr chan error
	requested    chan struct{}
}

func (g *racingApprovalGate) NeedsApproval(context.Context, uint64, string, string) bool { return true }
func (g *racingApprovalGate) IsEnabled(context.Context, uint64, string, string) (bool, error) {
	return true, nil
}

func (g *racingApprovalGate) RequestAndWait(ctx context.Context, _ approval.PendingRequest) (approval.Decision, error) {
	select {
	case <-g.requested:
	default:
		close(g.requested)
	}
	<-ctx.Done()
	g.waitedCtxErr <- ctx.Err()
	// Simulate an approval response arriving at the same moment as the
	// deadline. The post-approval path must not escape the parent deadline.
	return approval.Decision{Approved: true}, nil
}

// Approval restoration after a wait must not escape the parent/round deadline.
func TestRealMCPToolApprovalRestoreDoesNotEscapeParentDeadline(t *testing.T) {
	utils.SetSSRFWhitelistFromRaw("127.0.0.1")
	t.Cleanup(utils.ResetSSRFWhitelistForTest)
	var attempts atomic.Int32
	handler := newStartedMCPHandler()
	server := sdkserver.NewMCPServer("approval-mcp", "1", sdkserver.WithToolCapabilities(false))
	server.AddTool(sdkmcp.NewTool("approval_tool", sdkmcp.WithString("id", sdkmcp.Required())),
		handler.wrap(&attempts, false))
	httpServer := httptest.NewServer(sdkserver.NewStreamableHTTPServer(server, sdkserver.WithStateLess(true)))
	defer httpServer.Close()
	manager := internalmcp.NewMCPManager(nil)
	defer manager.Shutdown()
	ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(7))
	gate := &racingApprovalGate{
		waitedCtxErr: make(chan error, 1),
		requested:    make(chan struct{}),
	}
	service := &types.MCPService{
		ID: "approval-mcp", TenantID: 7, Name: "ApprovalMCP", Enabled: true,
		URL: &httpServer.URL, TransportType: types.MCPTransportHTTPStreamable,
		AdvancedConfig: &types.MCPAdvancedConfig{Timeout: 300},
	}
	registry := agenttools.NewToolRegistry()
	_, err := agenttools.RegisterMCPTools(ctx, registry, []*types.MCPService{service}, manager, gate, 0, nil, nil)
	require.NoError(t, err)
	raw, _ := json.Marshal(map[string]any{
		"mode":      "describe",
		"server_id": "approval-mcp",
		"tool_name": "approval_tool",
	})
	describeResult, err := registry.ExecuteTool(ctx, agenttools.ToolDiscoverMCPTools, raw)
	require.NoError(t, err)
	require.True(t, describeResult.Success, describeResult.Error)
	var described struct {
		ToolRef string `json:"tool_ref"`
	}
	require.NoError(t, json.Unmarshal([]byte(describeResult.Output), &described))
	callArgs, _ := json.Marshal(map[string]any{"tool_ref": described.ToolRef, "arguments": map[string]any{"id": "a"}})

	engine := newTestEngine(t, &mockChat{})
	engine.toolRegistry = registry
	parent, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	result := engine.runToolCall(parent,
		types.LLMToolCall{ID: "call-approval", Function: types.FunctionCall{
			Name: agenttools.ToolCallMCPTool, Arguments: string(callArgs),
		}}, 0, 1, 1, "session", "message")
	elapsed := time.Since(start)
	select {
	case <-gate.requested:
	case <-time.After(2 * time.Second):
		t.Fatal("approval gate was never asked")
	}
	select {
	case err := <-gate.waitedCtxErr:
		require.Error(t, err, "approval wait context must be canceled by the parent deadline")
	case <-time.After(2 * time.Second):
		t.Fatal("approval wait context was not canceled")
	}
	require.NotNil(t, result.Result)
	require.False(t, result.Result.Success,
		"approval racing the parent deadline must not execute the MCP tool")
	require.Zero(t, attempts.Load(), "the MCP server handler must not run past the parent deadline")
	require.Less(t, elapsed, 2*time.Second,
		"approval restore must not escape the parent deadline into the 60s/300s window")
}
