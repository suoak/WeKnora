package agent

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestFinalSynthesisReadyProviderUsagePrecedesFlush(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reject bool
	}{
		{name: "accepted"},
		{name: "publication_denied", reject: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				// Seed usage from an earlier stream so the expected value also
				// distinguishes one accumulation from replacing the turn total.
				state := &types.AgentState{TurnUsage: types.TokenUsage{TotalTokens: 7}}
				turn := &turnExecution{parent: parent, state: state}
				ctx := event.CapturePublications(context.WithValue(parent, turnExecutionKey{}, turn))
				model := &synthesisTimerChat{mockChat: &mockChat{}, stream: make(chan types.StreamResponse, 3)}
				engine := newTestEngine(t, model)
				timer := make(chan time.Time, 1)
				var published []string
				engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
					body := evt.Data.(event.AgentFinalAnswerData).Content
					if tc.reject && body == "buffered" {
						return access.ErrForbidden
					}
					published = append(published, body)
					return nil
				})
				coalescer := &synthesisCoalescer{
					maxBytes: synthesisCoalesceMaxBytes,
					maxHold:  synthesisCoalesceMaxHold,
					now:      time.Now,
					emit: func(body string) error {
						return engine.eventBus.Emit(ctx, event.Event{
							Type: event.EventAgentFinalAnswer,
							Data: event.AgentFinalAnswerData{Content: body},
						})
					},
				}
				coalescer.resetSegment()
				defer coalescer.discard()

				model.stream <- types.StreamResponse{
					ResponseType: types.ResponseTypeAnswer, Content: "first",
					Usage: &types.TokenUsage{TotalTokens: 3},
				}
				model.stream <- types.StreamResponse{
					ResponseType: types.ResponseTypeAnswer, Content: "buffered",
					Usage: &types.TokenUsage{TotalTokens: 5},
				}
				var seenUsage, usageAtFlush []int
				var terminalSeen, terminalAtFlush bool
				flushes := 0
				wait := &synthesisStreamWait{
					timer: func() <-chan time.Time { return timer },
					fire: func() error {
						defer close(model.stream)
						flushes++
						terminalAtFlush = terminalSeen
						usageAtFlush = append([]int(nil), seenUsage...)
						return coalescer.flush()
					},
				}
				result, err := engine.streamLLMToEventBusWithWait(
					ctx, emptyMessages(), &chat.ChatOptions{ToolChoice: "none"},
					func(chunk *types.StreamResponse, _ string) {
						if chunk.Usage != nil {
							seenUsage = append(seenUsage, chunk.Usage.TotalTokens)
						}
						terminalSeen = terminalSeen || chunk.Done
						if chunk.Done || chunk.Content == "" {
							return
						}
						require.NoError(t, coalescer.feed(chunk.Content))
						if chunk.Content != "buffered" {
							return
						}
						require.Equal(t, []string{"first"}, published)
						// Queue both signals on the consumer goroutine before it
						// probes either channel. This covers ready input at the
						// first probe, not arrivals after that probe has missed.
						timer <- time.Now()
						model.stream <- types.StreamResponse{
							ResponseType: types.ResponseTypeAnswer, Content: "tail", Done: true, FinishReason: "stop",
							Usage: &types.TokenUsage{TotalTokens: 8},
						}
						for _, tokens := range []int{11, 17} {
							model.stream <- types.StreamResponse{
								ResponseType: types.ResponseTypeAnswer,
								Usage:        &types.TokenUsage{TotalTokens: tokens},
							}
						}
					},
					wait,
				)
				require.Equal(t, 1, flushes)
				require.True(t, terminalAtFlush, "the already readable terminal must be processed before the timer")
				require.Equal(t, []int{3, 5, 8, 11, 17}, usageAtFlush)
				require.NotNil(t, result)
				require.NotNil(t, result.Usage)
				require.Equal(t, 17, result.Usage.TotalTokens)
				require.Equal(t, 24, state.TurnUsage.TotalTokens, "add exactly one latest provider snapshot")
				require.Equal(t, "firstbufferedtail", result.Content)
				if tc.reject {
					require.ErrorIs(t, err, access.ErrForbidden)
					require.True(t, event.IsPublicationFailure(err))
					require.Equal(t, []string{"first"}, published)
				} else {
					require.NoError(t, err)
					require.Equal(t, "stop", result.FinishReason)
					require.Equal(t, []string{"first", "buffered"}, published)
				}
			})
		})
	}
}

func TestFinalSynthesisRejectedTerminalDiscardsTimedBuffer(t *testing.T) {
	for _, tc := range []struct {
		name     string
		terminal types.StreamResponse
		wantErr  string
	}{
		{
			name: "error",
			terminal: types.StreamResponse{
				ResponseType: types.ResponseTypeError, Content: "synthetic provider rejection", Done: true,
			},
			wantErr: "synthetic provider rejection",
		},
		{
			name: "incomplete",
			terminal: types.StreamResponse{
				ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: types.FinishReasonIncomplete,
			},
			wantErr: types.StreamEndedEarlyError,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				state := &types.AgentState{TurnUsage: types.TokenUsage{TotalTokens: 7}}
				ctx := context.WithValue(parent, turnExecutionKey{}, &turnExecution{parent: parent, state: state})
				model := &synthesisTimerChat{mockChat: &mockChat{}, stream: make(chan types.StreamResponse)}
				engine := newTestEngine(t, model)
				recorder := &synthesisAnswerRecorder{}
				recorder.attach(engine)
				referenceEvents := 0
				engine.eventBus.On(event.EventAgentReferences, func(context.Context, event.Event) error {
					referenceEvents++
					return nil
				})
				result := make(chan error, 1)
				go func() {
					result <- engine.streamFinalAnswerToEventBus(
						ctx, "synthetic query", state, "session", emptyMessages(),
					)
				}()
				send := func(chunk types.StreamResponse) {
					select {
					case model.stream <- chunk:
					case err := <-result:
						t.Fatalf("synthesis returned before accepting the fixture frame: %v", err)
					}
				}
				send(types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: "first"})
				send(types.StreamResponse{
					ResponseType: types.ResponseTypeAnswer, Content: "buffered",
					Usage: &types.TokenUsage{TotalTokens: 5},
				})
				badTerminal := tc.terminal
				badTerminal.Usage = &types.TokenUsage{TotalTokens: 17}
				send(badTerminal)
				synctest.Wait()
				body, _, _, _ := recorder.snapshot()
				require.Equal(t, "first", body, "the remainder is still private when the rejected terminal arrives")

				// Keep the provider open through the hold timeout. The only
				// ready input at expiration is the coalescing timer.
				<-time.After(synthesisCoalesceMaxHold + time.Millisecond)
				synctest.Wait()
				close(model.stream)
				require.ErrorContains(t, <-result, tc.wantErr)
				body, _, _, frames := recorder.snapshot()
				require.Equal(t, "first", body, "a timer cannot release the remainder after a rejected terminal")
				require.Zero(t, synthesisAnswerDoneCount(frames))
				require.Zero(t, referenceEvents)
				require.False(t, state.IsComplete)
				require.Empty(t, state.FinalAnswer)
				require.Empty(t, state.KnowledgeRefs)
				require.Equal(t, 24, state.TurnUsage.TotalTokens, "retain the rejected stream's final usage once")
			})
		})
	}
}
