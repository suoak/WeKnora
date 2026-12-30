package agent

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/api"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// reserveRegressionChat reproduces four slow retrieval/rerank batches. An
// additional ordinary think consumes the shorter parent's remaining minute;
// the finalizer can produce text only if scheduling preserves that minute.
type reserveRegressionChat struct {
	*mockChat
	clock           *virtualClock
	ordinary, final int
	finalDeadline   time.Time
	finalOptions    chat.ChatOptions
	finalError      error
}

func TestGenerationReserveEligibilityAndLimits(t *testing.T) {
	start := time.Now()
	valid := func() types.ToolCall {
		return types.ToolCall{Name: "search_knowledge", Result: &types.ToolResult{
			Success: true, Data: map[string]any{"results": []map[string]any{{
				"chunk_id": "chunk", "knowledge_id": "doc", "content": "body",
			}}},
		}}
	}
	for _, tc := range []struct {
		name  string
		alter func(*types.ToolCall)
	}{
		{"failed", func(c *types.ToolCall) { c.Result.Success = false }},
		{"truncated", func(c *types.ToolCall) { c.Result.Data["truncated"] = true }},
		{"pagination", func(c *types.ToolCall) { c.Result.Data["has_more"] = true }},
		{"continuation", func(c *types.ToolCall) { c.Result.Data["next_offset"] = 2 }},
		{"partial_failure", func(c *types.ToolCall) { c.Result.Data["partial_failures"] = []string{"failed scope"} }},
		{"budget_omission", func(c *types.ToolCall) { c.Result.Data["omitted_for_budget"] = 1 }},
		{"metadata", func(c *types.ToolCall) { c.Result.Data["results"] = []map[string]any{{"chunk_id": "c"}} }},
		{"required_read", func(c *types.ToolCall) { c.Name = "read_document" }},
		{"external", func(c *types.ToolCall) { c.Name = "call_mcp_tool" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := valid()
			tc.alter(&call)
			require.False(t, completeSearchBatch([]types.ToolCall{valid(), call}))
		})
	}
	p := &retrievalProgress{started: start, completeSearchEvidence: completeSearchBatch([]types.ToolCall{valid()})}
	require.False(t, p.reserveGeneration(start.Add(140*time.Second)), "default overall window still has 100 seconds")
	p.parentDeadline = start.Add(200 * time.Second)
	require.False(t, p.reserveGeneration(start.Add(139*time.Second)))
	require.True(t, p.reserveGeneration(start.Add(140*time.Second)))
	require.Equal(t, start.Add(180*time.Second), p.retrievalDeadline())
	require.Equal(t, start.Add(200*time.Second), p.synthesisDeadline(start.Add(140*time.Second)))
	require.False(t, p.reserveGeneration(start.Add(200*time.Second)))
	p.accessDenied = access.ErrForbidden
	require.False(t, p.reserveGeneration(start.Add(140*time.Second)))
	p.accessDenied = nil
	p.disabled = true
	require.False(t, p.reserveGeneration(start.Add(140*time.Second)))
}

func TestGenerationReserveRejectsInvalidStreams(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chunks []types.StreamResponse
	}{
		{"truncated", finalSynthesisContractChunks("partial body", "length")},
		{"unverified_terminal", finalSynthesisContractChunks("body", "unknown")},
		{"incomplete", finalSynthesisContractChunks("partial body", types.FinishReasonIncomplete)},
		{"reasoning_only", finalSynthesisContractChunks("<think>hidden</think>", "stop")},
		{"error_after_body", []types.StreamResponse{
			{ResponseType: types.ResponseTypeAnswer, Content: "partial body"},
			{ResponseType: types.ResponseTypeError, Content: "transport error"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := &mockChat{responses: []mockResponse{{chunks: tc.chunks}}}
			e := newTestEngine(t, model)
			s := &types.AgentState{}
			p := &retrievalProgress{started: time.Now(), stopReason: retrievalStopGenerationReserve}
			turn := &turnExecution{parent: context.Background(), state: s, retrieval: p}
			ctx := context.WithValue(turn.parent, turnExecutionKey{}, turn)
			done := 0
			e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
				if evt.Data.(event.AgentFinalAnswerData).Done {
					done++
				}
				return nil
			})
			err := e.streamFinalAnswerToEventBus(ctx, "q", s, "s", emptyMessages())
			require.Error(t, err)
			require.False(t, s.IsComplete)
			require.Empty(t, s.FinalAnswer)
			require.Zero(t, done)
			require.Equal(t, 1, model.callCount)
			require.Error(t, e.streamFinalAnswerToEventBus(ctx, "q", s, "s", emptyMessages()))
			require.Equal(t, 1, model.callCount, "one billed final generation only")
		})
	}
}

func TestGenerationFailureClassificationUsesActualCall(t *testing.T) {
	childErr := &generationFailure{cause: context.DeadlineExceeded}
	failure := classifyExecutionFailure(context.Background(), nil, childErr)
	require.Equal(t, "synthesis_failed", failure.Code)
	require.Equal(t, "final_answer", failure.Stage)
	require.Equal(t, "synthesis", failure.DeadlineOrigin)
	parent, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	failure = classifyExecutionFailure(parent, nil, childErr)
	require.Equal(t, "deadline_exceeded", failure.Code)
	require.Equal(t, "parent", failure.DeadlineOrigin)
	failure = classifyExecutionFailure(parent, nil, errors.Join(childErr, access.ErrForbidden))
	require.Equal(t, "access_denied", failure.Code)
	failure = classifyExecutionFailure(context.Background(), nil, context.DeadlineExceeded)
	require.Equal(t, "deadline_exceeded", failure.Code, "no final call marker means no generation failure")
}

func TestGenerationReserveActualGenerationTimeout(t *testing.T) {
	clock := newVirtualClock()
	start := clock.Now()
	model := &reserveRegressionChat{mockChat: &mockChat{}, clock: clock, finalError: context.DeadlineExceeded}
	e := newTestEngine(t, model)
	e.now = clock.Now
	s := &types.AgentState{}
	p := &retrievalProgress{
		started: start, parentDeadline: start.Add(200 * time.Second), stopReason: retrievalStopGenerationReserve,
	}
	clock.Advance(140 * time.Second)
	turn := &turnExecution{parent: context.Background(), state: s, retrieval: p}
	ctx := context.WithValue(turn.parent, turnExecutionKey{}, turn)
	err := e.streamFinalAnswerToEventBus(ctx, "q", s, "s", emptyMessages())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, 1, model.final)
	require.False(t, s.IsComplete)
	// Merely observing a later timestamp past the recorded parent deadline
	// cannot turn an actual generation error into a parent cancellation.
	clock.Advance(61 * time.Second)
	failure := e.lifecycleFailure(ctx, s, &loopGuards{retrieval: *p}, err, start)
	require.Equal(t, "synthesis_failed", failure.Code)
	require.Equal(t, "synthesis", failure.DeadlineOrigin)
}

func TestGenerationReserveCancellationAndRevocation(t *testing.T) {
	for _, revoked := range []bool{false, true} {
		t.Run(fmt.Sprint("revoked=", revoked), func(t *testing.T) {
			parent, cancel := context.WithCancel(context.Background())
			defer cancel()
			p := &retrievalProgress{started: time.Now(), stopReason: retrievalStopGenerationReserve}
			inner := &mockChat{responses: []mockResponse{plainAnswerResponse("must not commit")}}
			model := &delayedChat{inner: inner, run: func(int) {
				if revoked {
					p.accessDenied = access.ErrForbidden
				}
				cancel()
			}}
			e := newTestEngine(t, model)
			s := &types.AgentState{}
			turn := &turnExecution{parent: parent, state: s, retrieval: p}
			ctx := context.WithValue(parent, turnExecutionKey{}, turn)
			done := 0
			e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
				if evt.Data.(event.AgentFinalAnswerData).Done {
					done++
				}
				return nil
			})
			err := e.streamFinalAnswerToEventBus(ctx, "q", s, "s", emptyMessages())
			if revoked {
				require.ErrorIs(t, err, access.ErrForbidden)
			} else {
				require.ErrorIs(t, err, context.Canceled)
			}
			require.False(t, s.IsComplete)
			require.Empty(t, s.FinalAnswer)
			require.Zero(t, done)
		})
	}
}

func (m *reserveRegressionChat) ChatStream(ctx context.Context, messages []chat.Message,
	opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	if opts.ToolChoice == "none" {
		m.final++
		m.finalDeadline, _ = ctx.Deadline()
		m.finalOptions = *opts
		if m.finalError != nil {
			return nil, m.finalError
		}
		return m.mockChat.ChatStream(ctx, messages, opts)
	}
	m.ordinary++
	if m.ordinary > 4 {
		m.clock.Advance(60 * time.Second)
		return nil, context.DeadlineExceeded
	}
	return m.mockChat.ChatStream(ctx, messages, opts)
}

func TestGenerationReserveFourReranksPreserveFinalBody(t *testing.T) {
	clock := newVirtualClock()
	start := clock.Now()
	model := &reserveRegressionChat{mockChat: &mockChat{}, clock: clock}
	for i := 0; i < 4; i++ {
		model.responses = append(model.responses, retrievalToolResponse(fmt.Sprint("search-", i),
			"search_knowledge", `{"query":"new lead"}`))
	}
	model.responses = append(model.responses, plainAnswerResponse("Verified evidence summary"))
	e := newTestEngine(t, model, withMaxIterations(10))
	thinking := true
	e.config.Thinking = &thinking
	e.config.ReasoningEffort = "high"
	e.now = clock.Now
	e.toolRegistry = agenttools.NewToolRegistry()
	tool := newResultSequenceTool("search_knowledge", func(i int) map[string]any {
		return map[string]any{"results": []map[string]any{{
			"chunk_id": fmt.Sprint("chunk-", i), "knowledge_id": "doc", "content": "verified body",
		}}}
	})
	tool.onCall = func(int) { clock.Advance(35 * time.Second) }
	e.toolRegistry.RegisterTool(tool)
	parent, cancel := context.WithDeadline(context.Background(), start.Add(200*time.Second))
	defer cancel()
	var answers []event.AgentFinalAnswerData
	settled := 0
	e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		answers = append(answers, evt.Data.(event.AgentFinalAnswerData))
		return nil
	})
	e.eventBus.On(event.EventAgentComplete, func(context.Context, event.Event) error { settled++; return nil })
	s, err := e.executeLoop(parent, &types.AgentState{}, "summarize", emptyMessages(), nil, "s", "m")
	require.NoError(t, err)
	require.Equal(t, 4, tool.count())
	require.Equal(t, 4, model.ordinary)
	require.Equal(t, 1, model.final)
	require.Equal(t, start.Add(200*time.Second), model.finalDeadline)
	require.NotNil(t, model.finalOptions.Thinking)
	require.False(t, *model.finalOptions.Thinking)
	require.Equal(t, api.ReasoningOff, model.finalOptions.ReasoningEffort)
	require.NotNil(t, e.config.Thinking, "final synthesis never mutates user configuration")
	require.True(t, *e.config.Thinking)
	require.Equal(t, "high", e.config.ReasoningEffort)
	require.True(t, s.IsComplete)
	require.Equal(t, "Verified evidence summary", s.FinalAnswer)
	body, done := terminalAnswerSnapshot(answers)
	require.Equal(t, s.FinalAnswer, body)
	require.Equal(t, 1, done)
	require.Equal(t, 1, settled)
}
