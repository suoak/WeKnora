package agent

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// Adversarial check 1: parent cancels during the stalling round of
// consecutiveLength fallback (finishStalledTurn at engine.go:1128 runs BEFORE
// engine.go:1173 parentCtx.Err() check!).
func TestAdversarialParentCancelDuringStalledLengthFallbackMustNotComplete(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	truncTool := mockResponse{chunks: []types.StreamResponse{{
		ResponseType: types.ResponseTypeAnswer,
		Content:      "let me write",
		ToolCalls: []types.LLMToolCall{{
			ID: "tc-1", Type: "function",
			Function: types.FunctionCall{Name: "search_knowledge", Arguments: `{"query":"x"}`},
		}},
		Done: true, FinishReason: "length",
	}}}
	responses := make([]mockResponse, maxConsecutiveLengthRounds)
	for i := range responses {
		responses[i] = truncTool
	}
	inner := &mockChat{responses: responses}
	model := &delayedChat{inner: inner, run: func(call int) {
		if call == maxConsecutiveLengthRounds-1 {
			cancel()
		}
	}}
	e := newTestEngine(t, model, withMaxIterations(10))
	done, complete := 0, 0
	e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		if evt.Data.(event.AgentFinalAnswerData).Done {
			done++
		}
		return nil
	})
	e.eventBus.On(event.EventAgentComplete, func(_ context.Context, _ event.Event) error {
		complete++
		return nil
	})
	s, err := e.executeLoop(parent, &types.AgentState{}, "q", emptyMessages(), nil, "s", "m")
	t.Logf("parent=%v err=%v IsComplete=%v final=%q done=%d complete=%d calls=%d",
		parent.Err(), err, s.IsComplete, s.FinalAnswer, done, complete, inner.callCount)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, s.IsComplete)
	require.Empty(t, s.FinalAnswer)
	require.Zero(t, done)
	require.Equal(t, 1, complete)
}

// Adversarial check 2: parent cancels during the stalling round of
// consecutiveSameContent fallback (finishStalledTurn at engine.go:1151 runs
// BEFORE engine.go:1173 parentCtx.Err() check!).
func TestAdversarialParentCancelDuringRepeatedContentFallbackMustNotComplete(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Plain rounds with an unrecognized finish reason (non-natural-stop, no
	// tool calls) trigger consecutiveSameContent -> finishStalledTurn.
	samePlain := mockResponse{chunks: []types.StreamResponse{{
		ResponseType: types.ResponseTypeAnswer,
		Content:      "repeating plain output",
		Done:         true,
		FinishReason: "other_non_stop",
	}}}
	totalRounds := maxRepeatedResponseRounds + 1
	responses := make([]mockResponse, totalRounds)
	for i := range responses {
		responses[i] = samePlain
	}
	inner := &mockChat{responses: responses}
	model := &delayedChat{inner: inner, run: func(call int) {
		if call == totalRounds-1 {
			cancel()
		}
	}}
	e := newTestEngine(t, model, withMaxIterations(10))
	done, complete := 0, 0
	e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		if evt.Data.(event.AgentFinalAnswerData).Done {
			done++
		}
		return nil
	})
	e.eventBus.On(event.EventAgentComplete, func(_ context.Context, evt event.Event) error {
		complete++
		return nil
	})
	s, err := e.executeLoop(parent, &types.AgentState{}, "q", emptyMessages(), nil, "s", "m")
	t.Logf("parent=%v err=%v IsComplete=%v final=%q done=%d complete=%d calls=%d",
		parent.Err(), err, s.IsComplete, s.FinalAnswer, done, complete, inner.callCount)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, s.IsComplete)
	require.Empty(t, s.FinalAnswer)
	require.Zero(t, done)
	require.Equal(t, 1, complete)
}

// Adversarial check 3: parent cancels during the last empty-content retry round.
func TestAdversarialParentCancelDuringEmptyFallbackMustNotComplete(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	total := 1 + maxEmptyResponseRetries
	responses := make([]mockResponse, total)
	for i := range responses {
		responses[i] = mockResponse{chunks: []types.StreamResponse{{
			ResponseType: types.ResponseTypeAnswer,
			Done:         true,
			FinishReason: "stop",
		}}}
	}
	inner := &mockChat{responses: responses}
	model := &delayedChat{inner: inner, run: func(call int) {
		if call == total-1 {
			cancel()
		}
	}}
	e := newTestEngine(t, model, withMaxIterations(10))
	done, complete := 0, 0
	e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		if evt.Data.(event.AgentFinalAnswerData).Done {
			done++
		}
		return nil
	})
	e.eventBus.On(event.EventAgentComplete, func(_ context.Context, evt event.Event) error {
		complete++
		return nil
	})
	s, err := e.executeLoop(parent, &types.AgentState{}, "q", emptyMessages(), nil, "s", "m")
	t.Logf("parent=%v err=%v IsComplete=%v final=%q done=%d complete=%d calls=%d",
		parent.Err(), err, s.IsComplete, s.FinalAnswer, done, complete, inner.callCount)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, s.IsComplete)
	require.Empty(t, s.FinalAnswer)
	require.Zero(t, done)
	require.Equal(t, 1, complete)
}

// Adversarial check 4: parent cancels during content_filter round.
func TestAdversarialParentCancelDuringContentFilterMustNotComplete(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	inner := &mockChat{responses: []mockResponse{{chunks: []types.StreamResponse{{
		ResponseType: types.ResponseTypeAnswer, Content: "filtered", Done: true, FinishReason: "content_filter",
	}}}}}
	model := &delayedChat{inner: inner, run: func(_ int) { cancel() }}
	e := newTestEngine(t, model, withMaxIterations(10))
	done, complete := 0, 0
	e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		if evt.Data.(event.AgentFinalAnswerData).Done {
			done++
		}
		return nil
	})
	e.eventBus.On(event.EventAgentComplete, func(_ context.Context, evt event.Event) error {
		complete++
		return nil
	})
	s, err := e.executeLoop(parent, &types.AgentState{}, "q", emptyMessages(), nil, "s", "m")
	t.Logf("parent=%v err=%v IsComplete=%v final=%q done=%d complete=%d calls=%d",
		parent.Err(), err, s.IsComplete, s.FinalAnswer, done, complete, inner.callCount)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, s.IsComplete)
	require.Empty(t, s.FinalAnswer)
	require.Zero(t, done)
	require.Equal(t, 1, complete)
}

// Adversarial check 5: real wall-clock retrieval round deadline expires right
// after a legitimate completed natural answer (parent still alive) -> natural
// answer is preserved with 0 forced synthesis and 1 settlement.
type realRoundRaceChat struct {
	*mockChat
	calls, forced int
}

func (m *realRoundRaceChat) ChatStream(
	ctx context.Context,
	msgs []chat.Message,
	opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	n := m.calls
	m.calls++
	if opts != nil && opts.ToolChoice == "none" {
		m.forced++
	}
	if n == 0 {
		return m.mockChat.ChatStream(ctx, msgs, opts)
	}
	ch := make(chan types.StreamResponse)
	go func() {
		defer close(ch)
		ch <- types.StreamResponse{
			ResponseType: types.ResponseTypeAnswer,
			Content:      "natural answer right before round deadline",
			Done:         true,
			FinishReason: "stop",
			Usage:        &types.TokenUsage{TotalTokens: 13},
		}
		<-ctx.Done()
	}()
	return ch, nil
}

func TestAdversarialRoundDeadlineOnlyPreservesCompletedNaturalAnswer(t *testing.T) {
	m := &realRoundRaceChat{mockChat: &mockChat{responses: []mockResponse{
		usageResponse(retrievalToolResponse("c1", "search_knowledge", `{"query":"q"}`), 4),
	}}}
	e, _ := retrievalEngineWithModels(t, m)
	e.now = nil
	e.retrievalBudgets = retrievalBudgets{
		retrieve:  60 * time.Millisecond,
		synthesis: 500 * time.Millisecond,
		overall:   time.Second,
	}
	done, settled := 0, 0
	var settledUsage int
	e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		if evt.Data.(event.AgentFinalAnswerData).Done {
			done++
		}
		return nil
	})
	e.eventBus.On(event.EventAgentComplete, func(_ context.Context, evt event.Event) error {
		settled++
		if u, ok := evt.Data.(event.AgentCompleteData).Usage.(*types.TokenUsage); ok && u != nil {
			settledUsage = u.TotalTokens
		}
		return nil
	})
	s, err := e.executeLoop(context.Background(), &types.AgentState{}, "q", emptyMessages(), nil, "s", "m")
	t.Logf("err=%v complete=%v final=%q calls=%d forced=%d done=%d settled=%d usage=%d",
		err, s.IsComplete, s.FinalAnswer, m.calls, m.forced, done, settled, settledUsage)
	require.NoError(t, err)
	require.True(t, s.IsComplete)
	require.Equal(t, "natural answer right before round deadline", s.FinalAnswer)
	require.Equal(t, 2, m.calls)
	require.Zero(t, m.forced)
	require.Equal(t, 1, done)
	require.Equal(t, 1, settled)
	require.Equal(t, 17, settledUsage)
}
