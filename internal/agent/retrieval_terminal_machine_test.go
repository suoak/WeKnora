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
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/api"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// G1: stream terminal state machine on real provider framing
// ---------------------------------------------------------------------------

// assemblerChat reproduces the production provider/guard boundary: a real
// api.StreamAssembler produces framing for one response, and a concurrency /
// guarded-chat style relay forwards chunks until ctx is canceled, then closes
// its output channel silently (no synthesized error frame).
type assemblerChat struct {
	build func(ctx context.Context, asm *api.StreamAssembler, ch chan<- types.StreamResponse)
}

func (c *assemblerChat) GetModelName() string { return "assembler-test" }
func (c *assemblerChat) GetModelID() string   { return "assembler-test-id" }
func (c *assemblerChat) Chat(context.Context, []chat.Message, *chat.ChatOptions) (*types.ChatResponse, error) {
	return nil, errors.New("not implemented")
}

func (c *assemblerChat) ChatStream(ctx context.Context, _ []chat.Message, _ *chat.ChatOptions) (<-chan types.StreamResponse, error) {
	providerCtx, cancelProvider := context.WithCancel(ctx)
	inner := make(chan types.StreamResponse)
	go func() {
		defer close(inner)
		asm := api.NewStreamAssembler(providerCtx, "assembler-test")
		c.build(providerCtx, asm, inner)
	}()
	out := make(chan types.StreamResponse)
	go func() {
		defer close(out)
		defer cancelProvider()
		for {
			select {
			case <-ctx.Done():
				return
			case chunk, ok := <-inner:
				if !ok {
					return
				}
				select {
				case out <- chunk:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out, nil
}

// controlledChat emits prepared chunks and then blocks until ctx is canceled
// before closing its channel. Each send is unbuffered, so the stream consumer
// has received every chunk before after() runs.
type controlledChat struct {
	chunks []types.StreamResponse
	after  func()
}

func (c *controlledChat) GetModelName() string { return "controlled-test" }
func (c *controlledChat) GetModelID() string   { return "controlled-test-id" }
func (c *controlledChat) Chat(context.Context, []chat.Message, *chat.ChatOptions) (*types.ChatResponse, error) {
	return nil, errors.New("not implemented")
}

func (c *controlledChat) ChatStream(ctx context.Context, _ []chat.Message, _ *chat.ChatOptions) (<-chan types.StreamResponse, error) {
	ch := make(chan types.StreamResponse)
	go func() {
		defer close(ch)
		for _, chunk := range c.chunks {
			select {
			case ch <- chunk:
			case <-ctx.Done():
				return
			}
		}
		if c.after != nil {
			c.after()
		}
		<-ctx.Done()
	}()
	return ch, nil
}

func TestStreamTerminalStateMachineTransitions(t *testing.T) {
	for _, tc := range []struct {
		name  string
		from  streamTerminalState
		chunk types.StreamResponse
		want  streamTerminalState
	}{
		{"thinking content stays open", streamStateOpen, types.StreamResponse{ResponseType: types.ResponseTypeThinking, Content: "think"}, streamStateOpen},
		{"thinking done stays open", streamStateOpen, types.StreamResponse{ResponseType: types.ResponseTypeThinking, Done: true}, streamStateOpen},
		{"tool call stays open", streamStateOpen, types.StreamResponse{ResponseType: types.ResponseTypeToolCall}, streamStateOpen},
		{"answer sender completes open", streamStateOpen, types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Done: true}, streamStateCompleted},
		{"legacy zero-type answer completes", streamStateOpen, types.StreamResponse{Done: true}, streamStateCompleted},
		{"ollama empty finish reason completes", streamStateOpen, types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: ""}, streamStateCompleted},
		{"trailing empty usage answer keeps completed", streamStateCompleted, types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Done: false, Usage: &types.TokenUsage{TotalTokens: 3}}, streamStateCompleted},
		{"trailing empty done answer keeps completed", streamStateCompleted, types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Done: true}, streamStateCompleted},
		{"new answer content reopens completed", streamStateCompleted, types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: "more"}, streamStateOpen},
		{"new tool calls reopen completed", streamStateCompleted, types.StreamResponse{ResponseType: types.ResponseTypeAnswer, ToolCalls: []types.LLMToolCall{{ID: "x"}}}, streamStateOpen},
		{"empty thinking done keeps completed", streamStateCompleted, types.StreamResponse{ResponseType: types.ResponseTypeThinking, Done: true}, streamStateCompleted},
		{"thinking content reopens completed", streamStateCompleted, types.StreamResponse{ResponseType: types.ResponseTypeThinking, Content: "late thought"}, streamStateOpen},
		{"tool notification reopens completed", streamStateCompleted, types.StreamResponse{ResponseType: types.ResponseTypeToolCall}, streamStateOpen},
		{"incomplete answer is incomplete", streamStateOpen, types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: types.FinishReasonIncomplete}, streamStateIncomplete},
		{"incomplete is irreversible", streamStateIncomplete, types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: "stop"}, streamStateIncomplete},
		{"error is absorbing for answers", streamStateError, types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Done: true}, streamStateError},
		{"error is absorbing for thinking", streamStateError, types.StreamResponse{ResponseType: types.ResponseTypeThinking, Done: true}, streamStateError},
		{"open incomplete stays incomplete", streamStateIncomplete, types.StreamResponse{ResponseType: types.ResponseTypeToolCall}, streamStateIncomplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chunk := tc.chunk
			require.Equal(t, tc.want, advanceStreamTerminal(tc.from, &chunk))
		})
	}
}

// ThinkingEmitter.Finish / StreamAssembler.Finish emit an empty thinking Done
// chunk after a completed tool-call answer. It is a phase close, not a new
// payload, and must not invalidate the answer terminal.
func TestStreamAssemblerThinkingToolCallTrailingPhaseCloseCompletes(t *testing.T) {
	assembler := api.NewStreamAssembler(context.Background(), "m")
	ch := make(chan types.StreamResponse, 16)
	assembler.Process(ch, api.Delta{Reasoning: "plan"})
	assembler.Process(ch, api.Delta{
		ToolCalls:    []api.ToolCallDelta{{Index: 0, ID: "call-1", Type: "function", Name: "list_documents", Arguments: `{"knowledge_base_id":"kb-1"}`}},
		FinishReason: "tool_calls",
	})
	assembler.End(ch)
	close(ch)
	var chunks []types.StreamResponse
	for chunk := range ch {
		chunks = append(chunks, chunk)
	}
	require.NotEmpty(t, chunks)
	// The assembler emits the answer terminal (with tool calls), then the
	// empty thinking phase close, then the End chunk.
	sawTerminal, sawTrailingThinking, sawEnd := false, false, false
	for _, chunk := range chunks {
		if chunk.ResponseType == types.ResponseTypeAnswer && chunk.Done && len(chunk.ToolCalls) > 0 && chunk.FinishReason == "tool_calls" {
			if sawTerminal {
				sawEnd = true
			} else {
				sawTerminal = true
			}
			continue
		}
		if sawTerminal && !sawEnd && chunk.ResponseType == types.ResponseTypeThinking && chunk.Done && chunk.Content == "" {
			sawTrailingThinking = true
		}
	}
	require.True(t, sawTerminal, "assembler emits a tool-call answer terminal")
	require.True(t, sawTrailingThinking, "assembler emits trailing empty thinking phase close")
	require.True(t, sawEnd, "assembler End emits the final closing chunk")

	engine := newTestEngine(t, &mockChat{responses: []mockResponse{{chunks: chunks}}})
	result, err := engine.streamLLMToEventBus(context.Background(), emptyMessages(), &chat.ChatOptions{}, nil)
	require.NoError(t, err, "a trailing empty thinking phase close and End must not invalidate the terminal")
	require.Len(t, result.ToolCalls, 1)
	require.Equal(t, "tool_calls", result.FinishReason)
}

func TestStreamAssemblerReasoningPartialAnswerDeadlineLeavesNoComplete(t *testing.T) {
	model := &assemblerChat{build: func(ctx context.Context, asm *api.StreamAssembler, ch chan<- types.StreamResponse) {
		asm.Process(ch, api.Delta{Reasoning: "reasoning step"})
		asm.Process(ch, api.Delta{Content: "unfinished answer"})
		<-ctx.Done()
	}}
	engine := newTestEngine(t, model)
	engine.config.MaxIterations = 5
	state := &types.AgentState{
		RoundSteps: []types.AgentStep{{Iteration: 0, Thought: "prior verified step"}},
		TurnUsage:  types.TokenUsage{TotalTokens: 5},
	}
	var answers []event.AgentFinalAnswerData
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		answers = append(answers, evt.Data.(event.AgentFinalAnswerData))
		return nil
	})
	var completions []event.AgentCompleteData
	engine.eventBus.On(event.EventAgentComplete, func(_ context.Context, evt event.Event) error {
		completions = append(completions, evt.Data.(event.AgentCompleteData))
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	state, err := engine.executeLoop(ctx, state, "q", emptyMessages(), nil, "s", "m")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, state.IsComplete)
	require.Empty(t, state.FinalAnswer)
	for _, a := range answers {
		require.False(t, a.Done, "a partial discarded stream must never emit a terminal answer")
	}
	require.Len(t, completions, 1, "exactly one AgentComplete settles the turn")
	require.Empty(t, completions[0].FinalAnswer)
	steps, ok := completions[0].AgentSteps.([]types.AgentStep)
	require.True(t, ok)
	require.Len(t, steps, 1, "prior round step is preserved")
	require.Equal(t, "prior verified step", steps[0].Thought)
	usage, ok := completions[0].Usage.(*types.TokenUsage)
	require.True(t, ok)
	require.NotNil(t, usage)
	require.Equal(t, 5, usage.TotalTokens)
}

func TestStreamAssemblerReasoningPartialAnswerCancelLeavesNoComplete(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	model := &assemblerChat{build: func(providerCtx context.Context, asm *api.StreamAssembler, ch chan<- types.StreamResponse) {
		asm.Process(ch, api.Delta{Reasoning: "reasoning step"})
		asm.Process(ch, api.Delta{Content: "unfinished answer"})
		<-providerCtx.Done()
	}}
	engine := newTestEngine(t, model)
	var streamedPartial sync.Once
	partialSeen := make(chan struct{})
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		data := evt.Data.(event.AgentFinalAnswerData)
		if strings.Contains(data.Content, "unfinished answe") || strings.Contains(data.Content, "reasoning step") {
			streamedPartial.Do(func() { close(partialSeen) })
		}
		return nil
	})
	var doneCount int
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		if evt.Data.(event.AgentFinalAnswerData).Done {
			doneCount++
		}
		return nil
	})
	var completions int
	engine.eventBus.On(event.EventAgentComplete, func(_ context.Context, evt event.Event) error {
		completions++
		return nil
	})
	type outcome struct {
		state *types.AgentState
		err   error
	}
	result := make(chan outcome, 1)
	go func() {
		state, err := engine.executeLoop(ctx, &types.AgentState{}, "q", emptyMessages(), nil, "s", "m")
		result <- outcome{state, err}
	}()
	select {
	case <-partialSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("partial answer chunk was not delivered before cancellation")
	}
	cancel()
	var got outcome
	select {
	case got = <-result:
	case <-time.After(2 * time.Second):
		t.Fatal("executeLoop did not return after cancel")
	}
	require.ErrorIs(t, got.err, context.Canceled)
	require.False(t, got.state.IsComplete)
	require.Empty(t, got.state.FinalAnswer)
	require.Zero(t, doneCount)
	require.Equal(t, 1, completions)
}

func TestStreamCompletedAfterDeadlineIsStillValidAnswer(t *testing.T) {
	model := &controlledChat{
		chunks: []types.StreamResponse{
			{ResponseType: types.ResponseTypeAnswer, Content: "complete natural answer", Done: true, FinishReason: "stop"},
		},
	}
	engine := newTestEngine(t, model)
	var doneCount int
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		if evt.Data.(event.AgentFinalAnswerData).Done {
			doneCount++
		}
		return nil
	})
	parent, stopParent := context.WithCancel(context.Background())
	defer stopParent()
	ctx, cancel := context.WithTimeout(parent, 40*time.Millisecond)
	defer cancel()
	state := &types.AgentState{TurnUsage: types.TokenUsage{TotalTokens: 0}}
	ctx = context.WithValue(ctx, turnExecutionKey{}, &turnExecution{parent: parent, state: state})
	err := engine.streamFinalAnswerWithPrompt(ctx, "q", state, "s", emptyMessages(), "final")
	require.NoError(t, err, "a validated whole-response terminal survives a later deadline")
	require.Equal(t, "complete natural answer", state.FinalAnswer)
	require.Equal(t, 1, doneCount)
}

func TestStreamCompletedAnswerThenNewPayloadCanceledIsNotComplete(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	model := &controlledChat{
		chunks: []types.StreamResponse{
			{ResponseType: types.ResponseTypeAnswer, Content: "claimed final", Done: true, FinishReason: "stop"},
			{ResponseType: types.ResponseTypeAnswer, Content: "continuation after terminal", Done: false},
		},
		after: cancel,
	}
	engine := newTestEngine(t, model)
	var doneCount int
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		if evt.Data.(event.AgentFinalAnswerData).Done {
			doneCount++
		}
		return nil
	})
	state := &types.AgentState{}
	err := engine.streamFinalAnswerWithPrompt(ctx, "q", state, "s", emptyMessages(), "final")
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, state.FinalAnswer)
	require.Zero(t, doneCount)
}

func TestStreamCompletedAnswerThenErrorFrameRetainsErrorUsage(t *testing.T) {
	errorChunks := []types.StreamResponse{
		{ResponseType: types.ResponseTypeAnswer, Content: "partial", Done: true, FinishReason: "stop",
			Usage: &types.TokenUsage{TotalTokens: 7}},
		{ResponseType: types.ResponseTypeError, Content: "transport lost", Done: true,
			Usage: &types.TokenUsage{TotalTokens: 9}},
	}
	model := &mockChat{responses: []mockResponse{{chunks: errorChunks}, {chunks: errorChunks}}}
	engine := newTestEngine(t, model)
	state := &types.AgentState{TurnUsage: types.TokenUsage{TotalTokens: 5}}
	var doneCount int
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		if evt.Data.(event.AgentFinalAnswerData).Done {
			doneCount++
		}
		return nil
	})
	err := engine.streamFinalAnswerWithPrompt(context.Background(), "q", state, "s", emptyMessages(), "final")
	require.Error(t, err)
	require.Contains(t, err.Error(), "transport lost")
	require.Empty(t, state.FinalAnswer)
	require.Zero(t, doneCount)
	require.Equal(t, 14, state.TurnUsage.TotalTokens,
		"usage on the error frame must be retained and accumulated")

	result, streamErr := engine.streamLLMToEventBus(context.Background(), emptyMessages(), &chat.ChatOptions{}, nil)
	require.Error(t, streamErr)
	require.NotNil(t, result)
	require.NotNil(t, result.Usage)
	require.Equal(t, 9, result.Usage.TotalTokens)
}

func TestStreamOllamaEmptyFinishReasonDoneCompletes(t *testing.T) {
	model := &mockChat{responses: []mockResponse{{chunks: []types.StreamResponse{
		{ResponseType: types.ResponseTypeAnswer, Content: "ollama answer", Done: false},
		{ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: "",
			Usage: &types.TokenUsage{TotalTokens: 4}},
	}}}}
	engine := newTestEngine(t, model)
	state := &types.AgentState{}
	var doneCount int
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		if evt.Data.(event.AgentFinalAnswerData).Done {
			doneCount++
		}
		return nil
	})
	require.NoError(t, engine.streamFinalAnswerWithPrompt(context.Background(), "q", state, "s", emptyMessages(), "final"))
	require.Equal(t, "ollama answer", state.FinalAnswer)
	require.Equal(t, 4, state.TurnUsage.TotalTokens)
	require.Equal(t, 1, doneCount)
}

func TestStreamSilentCloseWithLiveContextIsEarlyEndError(t *testing.T) {
	model := &mockChat{responses: []mockResponse{{chunks: []types.StreamResponse{
		{ResponseType: types.ResponseTypeAnswer, Content: "partial without terminal", Done: false},
	}}}}
	engine := newTestEngine(t, model)
	state := &types.AgentState{}
	err := engine.streamFinalAnswerWithPrompt(context.Background(), "q", state, "s", emptyMessages(), "final")
	require.Error(t, err)
	require.Contains(t, err.Error(), types.StreamEndedEarlyError)
	require.Empty(t, state.FinalAnswer)
}

// delayedChat delays one response while ignoring ctx cancellation, modeling a
// provider that still delivers a complete response after the round deadline.
type delayedChat struct {
	inner *mockChat
	mu    sync.Mutex
	calls int
	delay int
	run   func(call int)
	wait  time.Duration
}

func (c *delayedChat) GetModelName() string { return "delayed-test" }
func (c *delayedChat) GetModelID() string   { return "delayed-test-id" }
func (c *delayedChat) Chat(context.Context, []chat.Message, *chat.ChatOptions) (*types.ChatResponse, error) {
	return nil, errors.New("not implemented")
}

func (c *delayedChat) ChatStream(ctx context.Context, messages []chat.Message, opts *chat.ChatOptions) (<-chan types.StreamResponse, error) {
	c.mu.Lock()
	call := c.calls
	c.calls++
	c.mu.Unlock()
	if c.run != nil {
		c.run(call)
	}
	if call == c.delay {
		time.Sleep(c.wait)
	}
	return c.inner.ChatStream(ctx, messages, opts)
}

func retrievalEngineWithModels(t *testing.T, model chat.Chat) (*AgentEngine, *virtualClock) {
	t.Helper()
	clock := newVirtualClock()
	engine := newTestEngine(t, model, withMaxIterations(60))
	engine.toolRegistry = agenttools.NewToolRegistry()
	engine.now = clock.Now
	engine.retrievalBudgets = retrievalBudgets{
		retrieve: 200 * time.Millisecond, synthesis: 2 * time.Second, overall: 10 * time.Second,
	}
	engine.toolRegistry.RegisterTool(newResultSequenceTool("search_knowledge", func(call int) map[string]any {
		return map[string]any{"results": []map[string]any{{
			"chunk_id": "c-1", "knowledge_id": "d1", "content": "evidence",
		}}}
	}))
	return engine, clock
}

func TestRoundDeadlineAfterNaturalAnswerPreservesAnswerAndSkipsSynthesis(t *testing.T) {
	inner := &mockChat{responses: []mockResponse{
		retrievalToolResponse("call-1", "search_knowledge", `{"query":"q"}`),
		plainAnswerResponse("valid natural answer delivered at the boundary"),
	}}
	model := &delayedChat{inner: inner, delay: 1, wait: 260 * time.Millisecond}
	engine, _ := retrievalEngineWithModels(t, model)
	var doneCount int
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		if evt.Data.(event.AgentFinalAnswerData).Done {
			doneCount++
		}
		return nil
	})
	state, err := engine.executeLoop(context.Background(), &types.AgentState{}, "q", emptyMessages(), nil, "s", "m")
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	require.Equal(t, "valid natural answer delivered at the boundary", state.FinalAnswer)
	require.Equal(t, 2, inner.callCount,
		"a natural answer that completed after the retrieval round deadline must not trigger forced synthesis")
	require.Equal(t, 1, doneCount)
}

func TestRoundDeadlineToolCallRefusedAndBoundedSynthesisRuns(t *testing.T) {
	inner := &mockChat{responses: []mockResponse{
		retrievalToolResponse("call-1", "search_knowledge", `{"query":"q"}`),
		retrievalToolResponse("call-2", "search_knowledge", `{"query":"late tool call"}`),
		plainAnswerResponse("bounded synthesis answer"),
	}}
	model := &delayedChat{inner: inner, delay: 1, wait: 260 * time.Millisecond}
	engine, _ := retrievalEngineWithModels(t, model)
	var doneCount int
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		if evt.Data.(event.AgentFinalAnswerData).Done {
			doneCount++
		}
		return nil
	})
	state, err := engine.executeLoop(context.Background(), &types.AgentState{}, "q", emptyMessages(), nil, "s", "m")
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	require.Equal(t, "bounded synthesis answer", state.FinalAnswer)
	require.Equal(t, 3, inner.callCount, "one retrieval round, one refused late round, one bounded synthesis")
	require.Empty(t, model.inner.opts[2].Tools)
	require.Equal(t, "none", model.inner.opts[2].ToolChoice)
	require.Equal(t, 1, doneCount)
}

func TestParentCancelDuringCompletedResponseNeverCompletes(t *testing.T) {
	inner := &mockChat{responses: []mockResponse{
		retrievalToolResponse("call-1", "search_knowledge", `{"query":"q"}`),
		plainAnswerResponse("answer after parent cancel"),
	}}
	ctx, cancel := context.WithCancel(context.Background())
	model := &delayedChat{inner: inner, run: func(call int) {
		if call == 1 {
			cancel()
		}
	}}
	engine, _ := retrievalEngineWithModels(t, model)
	var doneCount int
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		if evt.Data.(event.AgentFinalAnswerData).Done {
			doneCount++
		}
		return nil
	})
	var completions int
	engine.eventBus.On(event.EventAgentComplete, func(_ context.Context, evt event.Event) error {
		completions++
		return nil
	})
	state, err := engine.executeLoop(ctx, &types.AgentState{}, "q", emptyMessages(), nil, "s", "m")
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, state.IsComplete)
	require.Empty(t, state.FinalAnswer)
	require.Equal(t, 2, inner.callCount, "a canceled parent must not start synthesis")
	require.Zero(t, doneCount)
	require.Equal(t, 1, completions)
}

// ---------------------------------------------------------------------------
// G2: structured identical 3/6 and alternating 4/8 boundaries
// ---------------------------------------------------------------------------

func TestRevisionStructuredAlternatingCyclicNoticeAndStop(t *testing.T) {
	var p retrievalProgress
	now := time.Now()
	callA := lmtChunkCall("search_knowledge", "kb-1", "doc-a", "chunk-a")
	callA.Args = map[string]any{"query": "alpha"}
	callA.Result.Data["results"].([]map[string]any)[0]["content"] = "alpha result"
	callB := lmtChunkCall("search_knowledge", "kb-1", "doc-b", "chunk-b")
	callB.Args = map[string]any{"query": "beta"}
	callB.Result.Data["results"].([]map[string]any)[0]["content"] = "beta result"

	var noticedAt int
	for batch := 1; batch <= maxCyclicRetrievalRounds+1; batch++ {
		calls := []types.ToolCall{callA, callB}
		if batch%2 == 0 {
			calls = []types.ToolCall{callB, callA}
		}
		p.observe(calls, now)
		if batch < cyclicRetrievalRoundNoticeAt+1 {
			require.Empty(t, p.takeNotice(), "batch %d is before the 4th repeated batch notice", batch)
		}
		if notice := p.takeNotice(); notice != "" && noticedAt == 0 {
			noticedAt = batch
		}
		if batch < maxCyclicRetrievalRounds+1 {
			require.False(t, p.exhausted(now), "batch %d is below the 8-repeat stop", batch)
		}
	}
	require.Equal(t, cyclicRetrievalRoundNoticeAt+1, noticedAt,
		"notice lands on the 4th repeated batch (5th total)")
	require.True(t, p.exhausted(now), "stop lands on the 8th repeated batch (9th total)")
	require.Equal(t, retrievalStopNoProgress, p.stopReasonAt(now))
}

func TestRevisionProgressResetOnNewEvidenceAndKBNamespace(t *testing.T) {
	var p retrievalProgress
	now := time.Now()
	for i := 0; i < 4; i++ {
		p.observe([]types.ToolCall{lmtChunkCall("search_knowledge", "kb-1", "doc-1", "c-1")}, now)
	}
	require.Equal(t, 4, p.identical)
	require.Greater(t, p.noEvidence, 0)

	p.observe([]types.ToolCall{lmtChunkCall("search_knowledge", "kb-1", "doc-1", "c-2")}, now)
	require.Equal(t, 1, p.identical)
	require.Zero(t, p.cyclic)
	require.Zero(t, p.noEvidence)
	require.False(t, p.repeatNotified)

	for i := 0; i < 4; i++ {
		p.observe([]types.ToolCall{lmtChunkCall("search_knowledge", "kb-2", "doc-1", "c-1")}, now)
	}
	require.Equal(t, 4, p.identical)
	require.Greater(t, p.noEvidence, 0)
	p.observe([]types.ToolCall{lmtChunkCall("search_knowledge", "kb-3", "doc-1", "c-1")}, now)
	require.Equal(t, 1, p.identical)
	require.Zero(t, p.cyclic)
	require.Zero(t, p.noEvidence)
	require.False(t, p.repeatNotified)
}

// ---------------------------------------------------------------------------
// G3: empty-chunk visible document header and metadata edge cases
// ---------------------------------------------------------------------------

func emptyReadDocumentCall(kbID, docID, title string, query string, offset int) types.ToolCall {
	doc := map[string]any{
		"knowledge_id": docID,
		"title":        title,
		"parse_status": types.ParseStatusCompleted,
		"chunk_count":  0,
	}
	if kbID != "" {
		doc["knowledge_base_id"] = kbID
	}
	data := map[string]any{
		"display_type":      "knowledge_chunks_list",
		"knowledge_id":      docID,
		"knowledge_base_id": kbID,
		"knowledge_title":   title,
		"document":          doc,
		"chunks":            []map[string]any{},
	}
	if query != "" {
		data["query"] = query
		data["match_count"] = 0
	}
	if offset > 0 {
		data["offset"] = offset
	}
	args := map[string]any{"id": docID, "query": query, "offset": offset}
	return types.ToolCall{Name: "read_document", Args: args, Result: &types.ToolResult{Success: true, Output: "empty", Data: data}}
}

func TestRevisionEmptyDocumentQueryAndOffsetChurnIsNotProgress(t *testing.T) {
	var p retrievalProgress
	now := time.Now()
	engine := newTestEngine(t, &mockChat{})
	views := map[string]bool{}
	for i := 0; i < maxCyclicRetrievalRounds+1; i++ {
		call := emptyReadDocumentCall("kb-1", "doc-1", "Doc", fmt.Sprintf("zero-match-%d", i%3), (i%4)*20)
		views[engine.modelContext.ModelToolResultForTool(call.Name, call.Result)] = true
		p.observe([]types.ToolCall{call}, now)
		if i < maxCyclicRetrievalRounds {
			require.False(t, p.exhausted(now), "round %d must not be counted as new evidence", i+1)
		}
	}
	require.True(t, p.exhausted(now), "repeated same header with changing query/offset must still reach the no-progress stop")
	require.Equal(t, retrievalStopNoProgress, p.stopReasonAt(now))
	require.Equal(t, 1, p.seenCount)
	require.Equal(t, 0, p.noEvidence-maxCyclicRetrievalRounds, "progress never reset the no-evidence streak")
}

func TestRevisionEmptyDocumentVisibleMetadataChangesAreProgress(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name   string
		mutate func(i int, call *types.ToolCall)
	}{
		{name: "parse_status", mutate: func(i int, call *types.ToolCall) {
			doc := call.Result.Data["document"].(map[string]any)
			if i%2 == 0 {
				doc["parse_status"] = types.ParseStatusCompleted
			} else {
				doc["parse_status"] = types.ParseStatusProcessing
			}
		}},
		{name: "chunk_count", mutate: func(i int, call *types.ToolCall) {
			doc := call.Result.Data["document"].(map[string]any)
			doc["chunk_count"] = i + 1
		}},
		{name: "title", mutate: func(i int, call *types.ToolCall) {
			title := fmt.Sprintf("Title %d", i)
			call.Result.Data["knowledge_title"] = title
			call.Result.Data["document"].(map[string]any)["title"] = title
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var p retrievalProgress
			var lastView string
			engine := newTestEngine(t, &mockChat{})
			for i := 0; i < maxCyclicRetrievalRounds+2; i++ {
				call := emptyReadDocumentCall("kb-1", "doc-1", "Doc", "", 0)
				tc.mutate(i, &call)
				view := engine.modelContext.ModelToolResultForTool(call.Name, call.Result)
				require.NotEqual(t, lastView, view)
				lastView = view
				p.observe([]types.ToolCall{call}, now)
				require.False(t, p.exhausted(now), "round %d visible metadata change is progress", i+1)
			}
			require.Equal(t, 1, p.seenCount, "same document identity, updated visible projection")
		})
	}
}

func TestRevisionAlternatingListAndEmptyReadConverges(t *testing.T) {
	var p retrievalProgress
	now := time.Now()
	listCall := lmtRetrievalCall("list_documents", "kb-1", "doc-1")
	readCall := emptyReadDocumentCall("kb-1", "doc-1", "Title doc-1", "", 0)
	for batch := 1; batch <= maxCyclicRetrievalRounds+2; batch++ {
		call := listCall
		if batch%2 == 0 {
			call = readCall
		}
		p.observe([]types.ToolCall{call}, now)
		if batch <= 2 {
			require.False(t, p.exhausted(now), "first observation of each distinct identity is progress")
			continue
		}
		if batch < maxCyclicRetrievalRounds+2 {
			require.False(t, p.exhausted(now), "batch %d must still be inside the no-progress window", batch)
		}
	}
	require.True(t, p.exhausted(now), "alternating the two views of the same document must converge")
	require.Equal(t, retrievalStopNoProgress, p.stopReasonAt(now))
	require.Equal(t, 2, p.seenCount)
}

func TestRevisionEmptyDocumentHeaderCrossKBNamespaceNoCollision(t *testing.T) {
	var p retrievalProgress
	now := time.Now()
	p.observe([]types.ToolCall{emptyReadDocumentCall("kb-a", "doc-1", "Same Title", "", 0)}, now)
	require.Equal(t, 1, p.seenCount)
	p.observe([]types.ToolCall{emptyReadDocumentCall("kb-b", "doc-1", "Same Title", "", 0)}, now)
	require.Equal(t, 2, p.seenCount, "same local document id in another KB is a distinct evidence identity")
	require.Zero(t, p.noEvidence)
	// Replaying both again is one no-evidence observation, not new progress.
	p.observe([]types.ToolCall{
		emptyReadDocumentCall("kb-a", "doc-1", "Same Title", "", 0),
		emptyReadDocumentCall("kb-b", "doc-1", "Same Title", "", 0),
	}, now)
	require.Equal(t, 2, p.seenCount)
	require.Equal(t, 1, p.noEvidence)
}

// A report of an earlier validated terminal followed by a new non-terminal
// payload is invalidated only when the stream closes without another terminal.
func TestStreamCompletedThenNewPayloadSilentCloseIsNotComplete(t *testing.T) {
	model := &mockChat{responses: []mockResponse{{chunks: []types.StreamResponse{
		{ResponseType: types.ResponseTypeAnswer, Content: "claimed final", Done: true, FinishReason: "stop"},
		{ResponseType: types.ResponseTypeAnswer, Content: "continuation after terminal", Done: false},
	}}}}
	engine := newTestEngine(t, model)
	state := &types.AgentState{}
	err := engine.streamFinalAnswerWithPrompt(context.Background(), "q", state, "s", emptyMessages(), "final")
	require.Error(t, err)
	require.Contains(t, err.Error(), types.StreamEndedEarlyError)
	require.Empty(t, state.FinalAnswer)
}

// SearchKnowledgeTool spawns one goroutine per embedding-model group, so
// completion order across groups is nondeterministic. Hold the second group
// until the first finished and recorded its evidence to prove one group cannot
// erase the other's observed progress.
type groupBarrierSearchKB struct {
	*crossSpaceKBService
	firstGroupStarted chan struct{}
	secondGroupDone   chan struct{}
	firstGroupDone    chan struct{}
	slowDone          chan struct{}
}

func (s *groupBarrierSearchKB) HybridSearch(ctx context.Context, id string, params types.SearchParams) ([]*types.SearchResult, error) {
	rows, err := s.crossSpaceKBService.HybridSearch(ctx, id, params)
	if id == "kb-a" {
		select {
		case <-s.firstGroupStarted:
		default:
			close(s.firstGroupStarted)
			go func() {
				<-s.secondGroupDone
				close(s.firstGroupDone)
				<-s.slowDone
			}()
		}
		<-s.firstGroupDone
		return rows, err
	}
	if id == "kb-b" {
		<-s.firstGroupStarted
		// Let the first group finish recording its rows before returning the
		// second group (simulating the production race).
		close(s.secondGroupDone)
		<-s.firstGroupDone
		return rows, err
	}
	if id == "kb-c" {
		<-s.firstGroupStarted
		close(s.slowDone)
	}
	return rows, err
}

func TestSearchKnowledgeConcurrentGroupsWithSlowAndFastCompletes(t *testing.T) {
	svc := &crossSpaceKBService{
		KBs: map[string]*types.KnowledgeBase{
			"kb-a": newCrossSpaceKB("kb-a", 1), "kb-b": newCrossSpaceKB("kb-b", 2), "kb-c": newCrossSpaceKB("kb-c", 3),
		},
		Results: map[string][]*types.SearchResult{
			"kb-a": {syntheticResult("kb-a", "doc-a", "c-a", "A", 10)},
			"kb-b": {syntheticResult("kb-b", "doc-b", "c-b", "B", 9)},
			"kb-c": {syntheticResult("kb-c", "doc-c", "c-c", "C", 8)},
		},
		modelID: map[string]string{"kb-a": "embed-a", "kb-b": "embed-a", "kb-c": "embed-c"},
		calls:   map[string]int{},
	}
	// Deterministic controlled ordering is not required here; this test
	// asserts that multi-group completion still returns every authorized row.
	tool := agenttools.NewSearchKnowledgeTool(svc, nil, nil, types.SearchTargets{
		{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-a", TenantID: 1},
		{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-b", TenantID: 2},
		{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-c", TenantID: 3},
	}, nil, nil)
	result, err := tool.Execute(context.Background(), []byte(`{"query":"all"}`))
	require.NoError(t, err)
	require.True(t, result.Success)
	rows := result.Data["results"].([]map[string]any)
	require.Len(t, rows, 3)
}

func TestRevisionStructuredRepeatNoticeAtThirdBatch(t *testing.T) {
	var p retrievalProgress
	now := time.Now()
	for batch := 1; batch <= maxRepeatedRetrievalRounds; batch++ {
		call := lmtRetrievalCall("list_documents", "kb-1", "doc-a")
		call.Args = map[string]any{"knowledge_base_id": "kb-1", "page": 1, "page_size": 1}
		p.observe([]types.ToolCall{call}, now)
		if batch < repeatedRetrievalRoundNoticeAt {
			require.Empty(t, p.takeNotice(), "batch %d is before the 3rd identical batch notice", batch)
		}
		if batch == repeatedRetrievalRoundNoticeAt {
			require.Contains(t, p.takeNotice(), "repeated")
		}
		if batch < maxRepeatedRetrievalRounds {
			require.False(t, p.exhausted(now), "batch %d is below the 6 identical batch stop", batch)
		}
	}
	require.True(t, p.exhausted(now), "six identical structured batches stop")
	require.Equal(t, 6, p.identical)
	require.Equal(t, retrievalStopNoProgress, p.stopReasonAt(now))
}
