package agent

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// synthesisTimerChat returns the test-owned stream directly so synctest can
// park the provider after the second visible increment without closing it.
type synthesisTimerChat struct {
	*mockChat
	stream chan types.StreamResponse
}

func (m *synthesisTimerChat) ChatStream(
	context.Context,
	[]chat.Message,
	*chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	return m.stream, nil
}

func TestFinalSynthesisFlushesBufferedBodyWhenProviderStalls(t *testing.T) {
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
		send(types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: "second"})
		synctest.Wait()

		body, calls, _, events := recorder.snapshot()
		require.Equal(t, "first", body, "first content is immediate; second is buffered")
		require.Equal(t, 1, calls)
		require.Len(t, events, 1)
		require.False(t, events[0].Done)
		bufferedAt := time.Now()

		time.Sleep(81 * time.Millisecond)
		synctest.Wait()
		body, calls, _, events = recorder.snapshot()
		require.Equal(t, "firstsecond", body,
			"the 80ms hold must publish the buffered second increment while the provider is still open")
		require.Equal(t, 2, calls, "the flush is one synchronous publication")
		require.Equal(t, "second", events[1].Content)
		require.False(t, events[1].Done)
		require.Zero(t, synthesisAnswerDoneCount(events), "no Done before the provider terminal")
		publishedAt := time.Now()
		require.GreaterOrEqual(t, publishedAt.Sub(bufferedAt), 80*time.Millisecond)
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
		require.True(t, events[len(events)-1].Done, "only the validated provider terminal emits Done")
	})
}
