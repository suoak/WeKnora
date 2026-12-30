package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// synthesisAnswerRecorder is a synchronous final-answer subscriber. Its
// optional delay models a slow SSE writer, so tests can compare callback count
// and accumulated handler wait against the raw chunk cadence.
type synthesisAnswerRecorder struct {
	mu    sync.Mutex
	delay time.Duration
	calls int
	wait  time.Duration
	body  strings.Builder
	items []event.AgentFinalAnswerData
}

func (r *synthesisAnswerRecorder) attach(engine *AgentEngine) {
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		data := evt.Data.(event.AgentFinalAnswerData)
		var waited time.Duration
		if r.delay > 0 {
			start := time.Now()
			time.Sleep(r.delay)
			waited = time.Since(start)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		r.calls++
		r.wait += waited
		r.body.WriteString(data.Content)
		r.items = append(r.items, data)
		return nil
	})
}

func (r *synthesisAnswerRecorder) snapshot() (string, int, time.Duration, []event.AgentFinalAnswerData) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.body.String(), r.calls, r.wait, append([]event.AgentFinalAnswerData(nil), r.items...)
}

func synthesisAnswerDoneCount(events []event.AgentFinalAnswerData) int {
	done := 0
	for _, item := range events {
		if item.Done {
			done++
		}
	}
	return done
}

func synthesisVisibleChunks(parts []string, tail string) []types.StreamResponse {
	chunks := make([]types.StreamResponse, 0, len(parts)+1)
	for _, part := range parts {
		chunks = append(chunks, types.StreamResponse{
			ResponseType: types.ResponseTypeAnswer,
			Content:      part,
		})
	}
	chunks = append(chunks, types.StreamResponse{
		ResponseType: types.ResponseTypeAnswer,
		Content:      tail,
		Done:         true,
		FinishReason: "stop",
		Usage:        &types.TokenUsage{TotalTokens: 9},
	})
	return chunks
}

// synthesisPacedChat pauses after a chosen chunk index. The receiver has
// already processed that chunk while the pause runs, so a following chunk can
// advance the wall clock past the bounded hold window deterministically.
type synthesisPacedChat struct {
	*mockChat
	afterChunk int
	pause      time.Duration
}

func (m *synthesisPacedChat) ChatStream(
	ctx context.Context,
	messages []chat.Message,
	opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	upstream, err := m.mockChat.ChatStream(ctx, messages, opts)
	if err != nil {
		return nil, err
	}
	out := make(chan types.StreamResponse)
	go func() {
		defer close(out)
		index := 0
		for chunk := range upstream {
			select {
			case out <- chunk:
			case <-ctx.Done():
				return
			}
			if index == m.afterChunk && m.pause > 0 {
				timer := time.NewTimer(m.pause)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return
				}
			}
			index++
		}
	}()
	return out, nil
}

// TestFinalSynthesisCoalescesSlowSubscriberWithSameInput is the primary red
// contract: the same chunk input reaches a slow synchronous subscriber with
// identical text, fewer synchronous callbacks and proportionally less handler
// wait. It also records the observed values for the verification report.
func TestFinalSynthesisCoalescesSlowSubscriberWithSameInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parts := make([]string, 0, 24)
		var original strings.Builder
		for i := 0; i < 24; i++ {
			part := fmt.Sprintf("%02dab", i)
			parts = append(parts, part)
			original.WriteString(part)
		}
		const tail = "Z"
		original.WriteString(tail)
		chunks := synthesisVisibleChunks(parts, tail)
		const slowDelay = 2 * time.Millisecond

		run := func(t *testing.T, delay time.Duration) (*synthesisAnswerRecorder, string, int, time.Duration,
			[]event.AgentFinalAnswerData,
		) {
			t.Helper()
			model := &mockChat{responses: []mockResponse{{chunks: chunks}}}
			engine := newTestEngine(t, model)
			recorder := &synthesisAnswerRecorder{delay: delay}
			recorder.attach(engine)
			state := &types.AgentState{}
			err := engine.streamFinalAnswerToEventBus(
				context.Background(), "synthetic query", state, "session", emptyMessages())
			require.NoError(t, err)
			require.True(t, state.IsComplete)
			require.Equal(t, original.String(), state.FinalAnswer)
			body, calls, wait, events := recorder.snapshot()
			return recorder, body, calls, wait, events
		}

		_, fastBody, fastCalls, _, fastEvents := run(t, 0)
		slowRecorder, slowBody, slowCalls, slowWait, slowEvents := run(t, slowDelay)
		naiveWait := time.Duration(len(chunks)) * slowDelay
		t.Logf("slow subscriber comparison: text_equal=%v raw_chunks=%d fast_callbacks=%d "+
			"slow_callbacks=%d slow_wait=%s naive_wait=%s fast_done=%d slow_done=%d",
			fastBody == slowBody && slowBody == original.String(), len(chunks), fastCalls, slowCalls,
			slowWait, naiveWait, synthesisAnswerDoneCount(fastEvents), synthesisAnswerDoneCount(slowEvents))
		require.Equal(t, original.String(), fastBody, "fast body must equal the original input text")
		require.Equal(t, original.String(), slowBody, "slow body must equal the original input text")
		require.Equal(t, fastBody, slowBody, "changing subscriber speed must not change the text")
		require.Equal(t, fastCalls, slowCalls, "callback count depends on chunks, not subscriber speed")
		require.Less(t, slowCalls, len(chunks), "coalescing must remove redundant synchronous callbacks")
		require.GreaterOrEqual(t, slowCalls, 2, "at least first content and terminal Done are published")
		require.LessOrEqual(t, slowCalls, 5, "bounded coalescing keeps callbacks far below raw chunk count")
		require.Equal(t, 1, synthesisAnswerDoneCount(slowEvents))
		require.Equal(t, parts[0], slowEvents[0].Content, "the first visible character is immediate")
		require.False(t, slowEvents[0].Done)
		require.Equal(t, 1, synthesisAnswerDoneCount(fastEvents))
		require.Less(t, slowWait, naiveWait/2,
			"slow subscriber cumulative wait must shrink with the callback count")

		// No asynchronous publication: after the synchronous call returns, no
		// further callback may arrive from a timer or goroutine.
		time.Sleep(15 * time.Millisecond)
		_, callsAfterWait, _, eventsAfterWait := slowRecorder.snapshot()
		require.Equal(t, slowCalls, callsAfterWait, "all callbacks are synchronous and complete before return")
		require.Len(t, eventsAfterWait, slowCalls)
	})
}

func runSynthesisWithRecorder(
	t *testing.T, model chat.Chat, delay time.Duration, setup func(*AgentEngine),
) (string, int, time.Duration, []event.AgentFinalAnswerData, *types.AgentState, error) {
	t.Helper()
	engine := newTestEngine(t, model)
	if setup != nil {
		setup(engine)
	}
	recorder := &synthesisAnswerRecorder{delay: delay}
	recorder.attach(engine)
	state := &types.AgentState{}
	err := engine.streamFinalAnswerToEventBus(
		context.Background(), "synthetic query", state, "session", emptyMessages())
	body, calls, wait, events := recorder.snapshot()
	return body, calls, wait, events, state, err
}

// TestFinalSynthesisFlushBounds covers deterministic wall-time and size bounds
// without any background timer: a paused stream flushes when the next chunk
// observes the elapsed hold, and a dense stream flushes at the byte bound.
func TestFinalSynthesisFlushBounds(t *testing.T) {
	t.Run("time_bound_sparse", func(t *testing.T) {
		model := &synthesisPacedChat{
			mockChat: &mockChat{responses: []mockResponse{{chunks: synthesisVisibleChunks(
				[]string{"first", "second", "third"}, "")}}},
			afterChunk: 1,
			pause:      180 * time.Millisecond,
		}
		start := time.Now()
		body, calls, _, events, state, err := runSynthesisWithRecorder(t, model, 0, nil)
		elapsed := time.Since(start)
		require.NoError(t, err)
		require.True(t, state.IsComplete)
		require.Equal(t, "firstsecondthird", state.FinalAnswer)
		require.Equal(t, state.FinalAnswer, body)
		require.Equal(t, 4, calls, "first, timer-flushed second, third, then terminal Done")
		require.GreaterOrEqual(t, elapsed, 180*time.Millisecond, "fixture actually crossed the hold window")
		require.Equal(t, "first", events[0].Content, "first visible chunk is not held")
		require.Equal(t, "second", events[1].Content, "paused second chunk flushes on the hold timer")
		require.False(t, events[1].Done)
		require.Equal(t, "third", events[2].Content, "third chunk remains its own buffered increment")
		require.False(t, events[2].Done)
		require.True(t, events[3].Done, "only the validated provider terminal emits Done")
		require.Equal(t, 1, synthesisAnswerDoneCount(events))
	})

	t.Run("size_bound_dense", func(t *testing.T) {
		painter := strings.Repeat("x", 100)
		parts := make([]string, 40)
		for i := range parts {
			parts[i] = painter
		}
		want := strings.Repeat(painter, len(parts))
		model := &mockChat{responses: []mockResponse{{chunks: synthesisVisibleChunks(parts, "")}}}
		body, calls, _, events, state, err := runSynthesisWithRecorder(t, model, 0, nil)
		require.NoError(t, err)
		require.True(t, state.IsComplete)
		require.Equal(t, want, state.FinalAnswer)
		require.Equal(t, state.FinalAnswer, body)
		require.LessOrEqual(t, calls, 12, "byte-bounded flushes stay far below 41 raw chunks")
		require.Equal(t, 1, synthesisAnswerDoneCount(events))
		require.Equal(t, parts[0], events[0].Content, "first visible chunk is not held")
		for _, item := range events {
			require.LessOrEqual(t, len(item.Content), 2048, "single publication stays bounded")
		}
	})

	t.Run("thinking_segment_boundary", func(t *testing.T) {
		chunks := []types.StreamResponse{
			{ResponseType: types.ResponseTypeAnswer, Content: "first"},
			{ResponseType: types.ResponseTypeAnswer, Content: "pre"},
			{ResponseType: types.ResponseTypeThinking, Content: "thought"},
			{ResponseType: types.ResponseTypeAnswer, Content: "post"},
			{ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: "stop"},
		}
		model := &mockChat{responses: []mockResponse{{chunks: chunks}}}
		body, _, _, events, state, err := runSynthesisWithRecorder(t, model, 0, nil)
		require.NoError(t, err)
		require.True(t, state.IsComplete)
		require.Equal(t, "firstprepost", state.FinalAnswer)
		require.Equal(t, state.FinalAnswer, body)
		require.Equal(t, 1, synthesisAnswerDoneCount(events))
		require.Equal(t, []string{"first", "p", "repost"}, synthesisNonDoneContents(events),
			"the decoder holds the res:// prefix suffix re across the thought boundary")
		for _, item := range events {
			require.NotContains(t, item.Content, "prepost", "never merge across a thought segment")
		}
	})

	t.Run("thinking_segment_boundary_decoded_prefix", func(t *testing.T) {
		chunks := []types.StreamResponse{
			{ResponseType: types.ResponseTypeAnswer, Content: "first"},
			{ResponseType: types.ResponseTypeAnswer, Content: "prefix"},
			{ResponseType: types.ResponseTypeThinking, Content: "thought"},
			{ResponseType: types.ResponseTypeAnswer, Content: "suffix"},
			{ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: "stop"},
		}
		model := &mockChat{responses: []mockResponse{{chunks: chunks}}}
		body, _, _, events, state, err := runSynthesisWithRecorder(t, model, 0, nil)
		require.NoError(t, err)
		require.True(t, state.IsComplete)
		require.Equal(t, "firstprefixsuffix", state.FinalAnswer)
		require.Equal(t, state.FinalAnswer, body)
		require.Equal(t, 1, synthesisAnswerDoneCount(events))
		require.Equal(t, []string{"first", "prefix", "suffix"}, synthesisNonDoneContents(events),
			"text before the thought segment flushes independently of the next segment")
		for _, item := range events {
			require.NotContains(t, item.Content, "prefixsuffix", "never merge across a thought segment")
		}
	})

	t.Run("tail_segment", func(t *testing.T) {
		parts := make([]string, 10)
		for i := range parts {
			parts[i] = fmt.Sprintf("p%02d ", i)
		}
		joined := strings.Join(parts, "")
		chunks := synthesisVisibleChunks(parts, "<th")
		model := &mockChat{responses: []mockResponse{{chunks: chunks}}}
		body, calls, _, events, state, err := runSynthesisWithRecorder(t, model, 0, nil)
		require.NoError(t, err)
		require.True(t, state.IsComplete)
		require.Equal(t, joined+"<th", state.FinalAnswer)
		require.Equal(t, state.FinalAnswer, body, "splitter tail must not be lost or duplicated")
		require.Equal(t, 1, synthesisAnswerDoneCount(events))
		require.LessOrEqual(t, calls, 4, "tail segment is drained before the single terminal Done")
		last := events[len(events)-1]
		require.True(t, last.Done, "terminal Done stays last")
		require.Equal(t, 1, strings.Count(body, "<th"))
	})
}

// synthesisCancelAfterChat delivers chunks synchronously until a chosen index
// is consumed, then cancels the parent and closes the stream.
type synthesisCancelAfterChat struct {
	*mockChat
	cancel      context.CancelFunc
	cancelAfter int
}

func (m *synthesisCancelAfterChat) ChatStream(
	ctx context.Context,
	messages []chat.Message,
	opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	upstream, err := m.mockChat.ChatStream(ctx, messages, opts)
	if err != nil {
		return nil, err
	}
	out := make(chan types.StreamResponse)
	go func() {
		defer close(out)
		index := 0
		for chunk := range upstream {
			select {
			case out <- chunk:
			case <-ctx.Done():
				return
			}
			if index == m.cancelAfter {
				m.cancel()
				return
			}
			index++
		}
	}()
	return out, nil
}

func TestFinalSynthesisCancellationDiscardsBufferedRemainder(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	model := &synthesisCancelAfterChat{
		mockChat: &mockChat{responses: []mockResponse{{chunks: synthesisVisibleChunks(
			[]string{"kept", "must-discard"}, "")}}},
		cancel:      cancel,
		cancelAfter: 1,
	}
	engine := newTestEngine(t, model)
	recorder := &synthesisAnswerRecorder{}
	recorder.attach(engine)
	state := &types.AgentState{}
	err := engine.streamFinalAnswerToEventBus(ctx, "synthetic query", state, "session", emptyMessages())
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, state.IsComplete)
	require.Empty(t, state.FinalAnswer)
	body, calls, _, events := recorder.snapshot()
	require.Equal(t, "kept", body, "only the already emitted first chunk survives cancellation")
	require.Equal(t, 1, calls)
	require.Zero(t, synthesisAnswerDoneCount(events), "cancellation never emits Done")
	require.Len(t, events, 1)
	require.False(t, events[0].Done)
	time.Sleep(15 * time.Millisecond)
	_, callsAfterWait, _, _ := recorder.snapshot()
	require.Equal(t, calls, callsAfterWait, "cancellation publishes no delayed remainder")
}

func synthesisNonDoneContents(events []event.AgentFinalAnswerData) []string {
	out := make([]string, 0, len(events))
	for _, item := range events {
		if !item.Done {
			out = append(out, item.Content)
		}
	}
	return out
}

func TestFinalSynthesisSubscriberFailureDiscardsRemainder(t *testing.T) {
	subscriberErr := errors.New("synthetic slow subscriber rejected publication")
	model := &mockChat{responses: []mockResponse{{chunks: synthesisVisibleChunks(
		[]string{"ok", "buffer", "more"}, "")}}}
	engine := newTestEngine(t, model)
	var attempts []string
	done := 0
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		data := evt.Data.(event.AgentFinalAnswerData)
		attempts = append(attempts, data.Content)
		if data.Done {
			done++
		}
		if len(attempts) == 2 {
			return subscriberErr
		}
		return nil
	})
	state := &types.AgentState{}
	err := engine.streamFinalAnswerToEventBus(
		context.Background(), "synthetic query", state, "session", emptyMessages())
	require.ErrorIs(t, err, subscriberErr)
	require.False(t, state.IsComplete)
	require.Empty(t, state.FinalAnswer)
	require.Zero(t, done)
	require.Equal(t, []string{"ok", "buffermo"}, attempts,
		"the decoder holds the trailing res:// prefix re; the coalesced remainder is attempted once")
	require.Len(t, attempts, 2)
	time.Sleep(15 * time.Millisecond)
	require.Len(t, attempts, 2, "no asynchronous retry after a synchronous subscriber failure")
}

func TestFinalSynthesisDecoderHoldoverTailOnSuccess(t *testing.T) {
	model := &mockChat{responses: []mockResponse{{chunks: synthesisVisibleChunks(
		[]string{"ok", "buffer", "more"}, "")}}}
	engine := newTestEngine(t, model)
	recorder := &synthesisAnswerRecorder{}
	recorder.attach(engine)
	state := &types.AgentState{}
	err := engine.streamFinalAnswerToEventBus(
		context.Background(), "synthetic query", state, "session", emptyMessages())
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	require.Equal(t, "okbuffermore", state.FinalAnswer)
	body, calls, _, events := recorder.snapshot()
	require.Equal(t, state.FinalAnswer, body, "held decoder suffix is restored exactly once")
	require.Equal(t, 3, calls, "first, coalesced middle, and validated terminal Done")
	require.Equal(t, []string{"ok", "buffermo"}, synthesisNonDoneContents(events))
	last := events[len(events)-1]
	require.True(t, last.Done)
	require.Equal(t, "re", last.Content, "the decoder-held suffix rides only the validated terminal Done")
	require.Equal(t, 1, synthesisAnswerDoneCount(events))
}

func TestFinalSynthesisCompletionFailureDiscardsBufferedRemainder(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chunks []types.StreamResponse
	}{
		{
			name: "provider_error",
			chunks: []types.StreamResponse{
				{ResponseType: types.ResponseTypeAnswer, Content: "keep"},
				{ResponseType: types.ResponseTypeAnswer, Content: "discard"},
				{ResponseType: types.ResponseTypeError, Content: "transport lost"},
			},
		},
		{
			name: "incomplete_close",
			chunks: []types.StreamResponse{
				{ResponseType: types.ResponseTypeAnswer, Content: "keep"},
				{ResponseType: types.ResponseTypeAnswer, Content: "discard"},
			},
		},
		{
			name: "incomplete_finish",
			chunks: []types.StreamResponse{
				{ResponseType: types.ResponseTypeAnswer, Content: "keep"},
				{ResponseType: types.ResponseTypeAnswer, Content: "discard"},
				{ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: types.FinishReasonIncomplete},
			},
		},
		{
			name: "reserve_rejects_unverified_terminal",
			chunks: []types.StreamResponse{
				{ResponseType: types.ResponseTypeAnswer, Content: "keep"},
				{ResponseType: types.ResponseTypeAnswer, Content: "discard"},
				{ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: "unknown"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := &mockChat{responses: []mockResponse{{chunks: tc.chunks}}}
			engine := newTestEngine(t, model)
			recorder := &synthesisAnswerRecorder{}
			recorder.attach(engine)
			state := &types.AgentState{}
			var err error
			if tc.name == "reserve_rejects_unverified_terminal" {
				p := &retrievalProgress{started: time.Now(), stopReason: retrievalStopGenerationReserve}
				turn := &turnExecution{parent: context.Background(), state: state, retrieval: p}
				ctx := context.WithValue(context.Background(), turnExecutionKey{}, turn)
				err = engine.streamFinalAnswerToEventBus(ctx, "synthetic", state, "session", emptyMessages())
			} else {
				err = engine.streamFinalAnswerToEventBus(
					context.Background(), "synthetic", state, "session", emptyMessages())
			}
			require.Error(t, err)
			require.False(t, state.IsComplete)
			require.Empty(t, state.FinalAnswer)
			body, _, _, events := recorder.snapshot()
			require.Equal(t, "keep", body, "buffered remainder is discarded when synthesis fails")
			require.Zero(t, synthesisAnswerDoneCount(events))
			require.Len(t, events, 1)
		})
	}
}

func TestFinalSynthesisReferencesKeepBufferedOrder(t *testing.T) {
	parts := []string{"Answer ", "part1 ", `<ref id="c1"/> done`}
	prepare := func(t *testing.T) (*AgentEngine, []types.StreamResponse) {
		t.Helper()
		chunks := synthesisVisibleChunks(parts, "")
		model := &mockChat{responses: []mockResponse{{chunks: chunks}}}
		engine := newTestEngine(t, model)
		engine.modelContext.RegisterSearchResults([]*types.SearchResult{{
			ID: "chunk-0-0", KnowledgeID: "doc-0", KnowledgeBaseID: "kb-1",
			KnowledgeTitle: "Doc 0", ChunkIndex: 1, ChunkType: "text",
		}})
		return engine, chunks
	}
	evidenceState := func() *types.AgentState {
		return &types.AgentState{RoundSteps: []types.AgentStep{{
			ToolCalls: []types.ToolCall{{
				Name: "search_knowledge",
				Result: &types.ToolResult{
					Success: true, Data: answerRefsSearchData(0, 1),
				},
			}},
		}}}
	}
	t.Run("reference_success", func(t *testing.T) {
		engine, _ := prepare(t)
		var order []string
		var preRefs strings.Builder
		var refsEvents, done, bufferedCalls int
		engine.eventBus.On(event.EventAgentReferences, func(_ context.Context, _ event.Event) error {
			refsEvents++
			order = append(order, "references")
			return nil
		})
		engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
			data := evt.Data.(event.AgentFinalAnswerData)
			if data.Done {
				done++
				order = append(order, "done")
				return nil
			}
			bufferedCalls++
			preRefs.WriteString(data.Content)
			order = append(order, "answer")
			return nil
		})
		state := evidenceState()
		err := engine.streamFinalAnswerToEventBus(
			context.Background(), "topic", state, "sess", emptyMessages())
		require.NoError(t, err)
		require.True(t, state.IsComplete)
		require.Equal(t, 1, refsEvents)
		require.Len(t, state.KnowledgeRefs, 1)
		require.Equal(t, 1, done)
		require.Equal(t, state.FinalAnswer, preRefs.String(),
			"buffered body drains before the references event and preserves exact text")
		require.LessOrEqual(t, bufferedCalls, 2, "body callbacks are coalesced before references commit")
		require.Equal(t, []string{"answer", "answer", "references", "done"}, order,
			"references and Done are never merged with body increments")
		require.NotContains(t, state.FinalAnswer, `<ref`)
		require.Contains(t, state.FinalAnswer, `<kb`)
	})

	t.Run("reference_permission_failure_fails_closed", func(t *testing.T) {
		engine, _ := prepare(t)
		var refsAttempts, done, bodyCalls int
		engine.eventBus.On(event.EventAgentReferences, func(_ context.Context, _ event.Event) error {
			refsAttempts++
			return access.ErrForbidden
		})
		engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
			data := evt.Data.(event.AgentFinalAnswerData)
			if data.Done {
				done++
				return nil
			}
			bodyCalls++
			return nil
		})
		state := evidenceState()
		err := engine.streamFinalAnswerToEventBus(
			context.Background(), "topic", state, "sess", emptyMessages())
		require.ErrorIs(t, err, access.ErrForbidden)
		require.False(t, state.IsComplete)
		require.Empty(t, state.FinalAnswer)
		require.Empty(t, state.KnowledgeRefs)
		require.Equal(t, 1, refsAttempts)
		require.Zero(t, done)
		require.LessOrEqual(t, bodyCalls, 2,
			"buffer remains bounded while a refused reference publication fails closed")
	})
}
