package agent

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// TestFinalSynthesisFirstByteGateAndHoldWindow pins the first-visible
// publication before the provider releases the next chunk, verifies the
// buffered second increment is not published at 79ms, and confirms it is
// published synchronously at 81ms while the provider remains open.
func TestFinalSynthesisFirstByteGateAndHoldWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		model := &synthesisTimerChat{mockChat: &mockChat{}, stream: make(chan types.StreamResponse)}
		engine := newTestEngine(t, model)
		recorder := &synthesisAnswerRecorder{}
		recorder.attach(engine)
		state := &types.AgentState{}
		result := make(chan error, 1)
		go func() {
			result <- engine.streamFinalAnswerToEventBus(
				ctx, "synthetic query", state, "session", emptyMessages())
		}()
		send := func(chunk types.StreamResponse) {
			t.Helper()
			select {
			case model.stream <- chunk:
			case err := <-result:
				t.Fatalf("synthesis stopped before accepting fixture chunk: %v", err)
			}
		}
		send(types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: "first"})
		synctest.Wait()
		body, calls, _, events := recorder.snapshot()
		require.Equal(t, "first", body, "first visible chunk publishes before the provider advances")
		require.Equal(t, 1, calls)
		require.Len(t, events, 1)
		require.False(t, events[0].Done)
		require.Zero(t, synthesisAnswerDoneCount(events))

		send(types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: "second"})
		synctest.Wait()
		body, calls, _, _ = recorder.snapshot()
		require.Equal(t, "first", body, "second visible increment is buffered")
		require.Equal(t, 1, calls)

		time.Sleep(79 * time.Millisecond)
		synctest.Wait()
		body, calls, _, events = recorder.snapshot()
		require.Equal(t, "first", body, "hold window must not publish early at 79ms")
		require.Equal(t, 1, calls)
		require.Zero(t, synthesisAnswerDoneCount(events))

		time.Sleep(2 * time.Millisecond)
		synctest.Wait()
		body, calls, _, events = recorder.snapshot()
		require.Equal(t, "firstsecond", body, "81ms crosses the bounded hold and flushes synchronously")
		require.Equal(t, 2, calls)
		require.Equal(t, "second", events[1].Content)
		require.False(t, events[1].Done)
		require.Zero(t, synthesisAnswerDoneCount(events))
		select {
		case err := <-result:
			t.Fatalf("synthesis completed before provider terminal: %v", err)
		default:
		}

		send(types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: "third"})
		send(types.StreamResponse{
			ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: "stop",
			Usage: &types.TokenUsage{TotalTokens: 9},
		})
		close(model.stream)
		require.NoError(t, <-result)
		require.True(t, state.IsComplete)
		require.Equal(t, "firstsecondthird", state.FinalAnswer)
		body, _, _, events = recorder.snapshot()
		require.Equal(t, state.FinalAnswer, body)
		require.Equal(t, 1, synthesisAnswerDoneCount(events))
	})
}

// TestFinalSynthesisLargeUTF8ChunksPreserveCodepointsAndBoundaries covers
// payloads above 4096 bytes of multi-byte UTF-8 across the first, middle and
// provisional-Done tail segments. Every publication stays within 2048 bytes
// and concatenation is lossless by complete UTF-8 code point.
func TestFinalSynthesisLargeUTF8ChunksPreserveCodepointsAndBoundaries(t *testing.T) {
	const first = "首段A"
	const tail = "尾段"
	firstPayload := strings.Repeat("界", 1400)
	middlePayload := strings.Repeat("文", 1400)
	tailPayload := strings.Repeat("字", 1400)
	want := first + firstPayload + middlePayload + tailPayload + tail
	require.Greater(t, len(want), 12*1024)
	require.Greater(t, len(firstPayload), 4096)
	require.Greater(t, len(middlePayload), 4096)
	require.Greater(t, len(tailPayload), 4096)

	chunks := []types.StreamResponse{
		{ResponseType: types.ResponseTypeAnswer, Content: first + firstPayload},
		{ResponseType: types.ResponseTypeAnswer, Content: middlePayload},
		{ResponseType: types.ResponseTypeAnswer, Content: tailPayload + tail, Done: true, FinishReason: "stop"},
	}
	model := &mockChat{responses: []mockResponse{{chunks: chunks}}}
	engine := newTestEngine(t, model)
	recorder := &synthesisAnswerRecorder{}
	recorder.attach(engine)
	var answerIDs []string
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		answerIDs = append(answerIDs, evt.ID)
		return nil
	})
	state := &types.AgentState{}
	err := engine.streamFinalAnswerToEventBus(
		context.Background(), "synthetic query", state, "session", emptyMessages())
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	require.Equal(t, want, state.FinalAnswer)

	body, calls, _, events := recorder.snapshot()
	require.Equal(t, state.FinalAnswer, body, "large multi-byte UTF-8 body must be lossless")
	require.Greater(t, calls, 1, "a >4096-byte body is split into bounded publications")
	for _, item := range events {
		require.LessOrEqual(t, len(item.Content), 2048, "each publication stays within bounded bytes")
		require.Equal(t, strings.ToValidUTF8(item.Content, "\ufffd"), item.Content,
			"publication must not split a UTF-8 code point")
	}
	require.Equal(t, 1, synthesisAnswerDoneCount(events))
	require.True(t, events[len(events)-1].Done)
	require.NotEmpty(t, answerIDs)
	for _, id := range answerIDs {
		require.Equal(t, answerIDs[0], id, "all large-body publications use the same answer event ID")
	}
}
