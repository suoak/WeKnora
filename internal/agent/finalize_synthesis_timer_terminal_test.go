package agent

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// TestFinalSynthesisRejectedTerminalStopsBufferedTimer covers a provider that
// reports an Error frame or an Incomplete Done frame but keeps the stream open
// for usage. Once the terminal is rejected, the buffered body must be dropped
// without waiting for the 80ms timer to publish it.
func TestFinalSynthesisRejectedTerminalStopsBufferedTimer(t *testing.T) {
	for _, mode := range []string{"provider_error", "incomplete_done"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				model := &synthesisTimerChat{mockChat: &mockChat{}, stream: make(chan types.StreamResponse)}
				engine := newTestEngine(t, model)
				engine.config.MaxIterations = 0
				state := &types.AgentState{TurnUsage: types.TokenUsage{TotalTokens: 5}}
				recorder := &synthesisAnswerRecorder{}
				recorder.attach(engine)
				var completions []event.AgentCompleteData
				engine.eventBus.On(event.EventAgentComplete, func(_ context.Context, evt event.Event) error {
					completions = append(completions, evt.Data.(event.AgentCompleteData))
					return nil
				})
				type outcome struct {
					state *types.AgentState
					err   error
				}
				result := make(chan outcome, 1)
				go func() {
					s, err := engine.executeLoop(ctx, state, "q", emptyMessages(), nil, "s", "m")
					result <- outcome{state: s, err: err}
				}()
				send := func(chunk types.StreamResponse) {
					t.Helper()
					select {
					case model.stream <- chunk:
					case got := <-result:
						t.Fatalf("synthesis stopped before accepting fixture chunk: %+v", got)
					}
				}
				send(types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: "first"})
				send(types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: "second"})
				send(types.StreamResponse{ResponseType: types.ResponseTypeAnswer})
				synctest.Wait()
				body, calls, _, events := recorder.snapshot()
				require.Equal(t, "first", body)
				require.Equal(t, 1, calls)
				require.Len(t, events, 1)

				// Send the rejected terminal and a trailing usage update without
				// closing the provider, then let the hold timer expire behind them.
				send(types.StreamResponse{
					ResponseType: types.ResponseTypeAnswer,
					Usage:        &types.TokenUsage{TotalTokens: 31},
				})
				if mode == "provider_error" {
					send(types.StreamResponse{
						ResponseType: types.ResponseTypeError, Content: "transport lost",
					})
				} else {
					send(types.StreamResponse{
						ResponseType: types.ResponseTypeAnswer, Done: true,
						FinishReason: types.FinishReasonIncomplete,
					})
				}
				time.Sleep(81 * time.Millisecond)
				synctest.Wait()
				body, calls, _, events = recorder.snapshot()
				require.Equal(t, "first", body,
					"a rejected terminal stops the timer and discards buffered body")
				require.Equal(t, 1, calls)
				require.Zero(t, synthesisAnswerDoneCount(events), "rejected terminal never emits Done")
				select {
				case got := <-result:
					t.Fatalf("stream settled before trailing usage/close: %+v", got)
				default:
				}

				// The stream remains open for a later cumulative usage frame.
				send(types.StreamResponse{
					ResponseType: types.ResponseTypeAnswer,
					Content:      "late",
					Usage:        &types.TokenUsage{TotalTokens: 41},
				})
				synctest.Wait()
				body, calls, _, events = recorder.snapshot()
				require.Equal(t, "first", body, "later frames cannot republish discarded remainder")
				require.Equal(t, 1, calls)
				require.Zero(t, synthesisAnswerDoneCount(events))
				close(model.stream)
				got := <-result
				require.Error(t, got.err)
				require.False(t, got.state.IsComplete)
				require.Empty(t, got.state.FinalAnswer)
				require.Equal(t, 5+41, got.state.TurnUsage.TotalTokens,
					"the trailing cumulative usage snapshot is collected once")
				require.Len(t, completions, 1, "failure settles exactly once")
				require.Empty(t, completions[0].FinalAnswer)
				require.NotNil(t, completions[0].Failure)
				usage, ok := completions[0].Usage.(*types.TokenUsage)
				require.True(t, ok)
				require.NotNil(t, usage)
				require.Equal(t, 5+41, usage.TotalTokens)
				body, calls, _, events = recorder.snapshot()
				require.Equal(t, "first", body, "closing cannot publish the discarded remainder")
				require.Equal(t, 1, calls)
				require.Zero(t, synthesisAnswerDoneCount(events))
			})
		})
	}
}
