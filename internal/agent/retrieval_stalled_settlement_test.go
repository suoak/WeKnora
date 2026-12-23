package agent

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestStalledGuardsCommitBeforeDoneCancellation(t *testing.T) {
	for _, mode := range []string{"length", "repeated", "empty"} {
		for _, cancellation := range []string{"before_response", "on_done"} {
			t.Run(mode+"/"+cancellation, func(t *testing.T) {
				parent, cancel := context.WithCancel(context.Background())
				defer cancel()
				var responses []mockResponse
				for i := 0; i < 3; i++ {
					r := plainAnswerResponse("")
					if mode == "repeated" {
						r = plainAnswerResponse("same")
						r.chunks[0].FinishReason = "other_non_stop"
					}
					if mode == "length" {
						r = retrievalToolResponse("tc", "search_knowledge", `{"query":"q"}`)
						r.chunks[0].Content = "partial"
						r.chunks[0].FinishReason = "length"
					}
					responses = append(responses, usageResponse(r, 7))
				}
				inner := &mockChat{responses: responses}
				model := &delayedChat{inner: inner, run: func(call int) {
					if call == 2 && cancellation == "before_response" {
						cancel()
					}
				}}
				e := newTestEngine(t, model, withMaxIterations(10))
				done, settlements, usage := 0, 0, 0
				e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
					if evt.Data.(event.AgentFinalAnswerData).Done {
						done++
						if cancellation == "on_done" {
							cancel()
						}
					}
					return nil
				})
				e.eventBus.On(event.EventAgentComplete, func(_ context.Context, evt event.Event) error {
					settlements++
					usage = evt.Data.(event.AgentCompleteData).Usage.(*types.TokenUsage).TotalTokens
					return nil
				})
				s, err := e.executeLoop(parent,
					&types.AgentState{TurnUsage: types.TokenUsage{TotalTokens: 5}},
					"q",
					emptyMessages(),
					nil,
					"s",
					"m")
				if cancellation == "before_response" {
					require.ErrorIs(t, err, context.Canceled)
					require.False(t, s.IsComplete)
					require.Empty(t, s.FinalAnswer)
					require.Zero(t, done)
				} else {
					require.NoError(t, err)
					require.True(t, s.IsComplete)
					require.NotEmpty(t, s.FinalAnswer)
					require.Equal(t, 1, done)
				}
				require.Equal(t, 3, inner.callCount)
				require.Equal(t, 26, s.TurnUsage.TotalTokens)
				require.Equal(t, 26, usage)
				require.Equal(t, 1, settlements)
				require.NotEmpty(t, s.RoundSteps, "retain even the final empty/cancelled attempt")
				if mode != "empty" {
					require.Len(t, s.RoundSteps, 3)
				}
				if mode == "length" && cancellation == "before_response" {
					require.Len(t, s.RoundSteps[2].ToolCalls, 1)
					require.Equal(t, "tc", s.RoundSteps[2].ToolCalls[0].ID)
				}
			})
		}
	}
}

func TestStalledFinalizationAuthorizationBoundary(t *testing.T) {
	for _, when := range []string{"already_cancelled", "provisional_text", "done", "stage_only"} {
		t.Run(when, func(t *testing.T) {
			parent, cancel := context.WithCancel(context.Background())
			defer cancel()
			s := &types.AgentState{}
			ctx := parent
			if when == "stage_only" {
				child, stop := context.WithCancel(parent)
				stop()
				ctx = context.WithValue(child, turnExecutionKey{}, &turnExecution{parent: parent, state: s})
			}
			if when == "already_cancelled" {
				cancel()
			}
			e := newTestEngine(t, &mockChat{})
			var events []event.AgentFinalAnswerData
			e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
				d := evt.Data.(event.AgentFinalAnswerData)
				events = append(events, d)
				if when == "provisional_text" && !d.Done || when == "done" && d.Done {
					cancel()
				}
				return nil
			})
			err := e.finishStalledTurn(ctx, s, "s", &types.ChatResponse{}, false)
			if when == "already_cancelled" || when == "provisional_text" {
				require.ErrorIs(t, err, context.Canceled)
				require.False(t, s.IsComplete)
				require.Empty(t, s.FinalAnswer)
				for _, d := range events {
					require.False(t, d.Done)
				}
			} else {
				require.NoError(t, err)
				require.True(t, s.IsComplete)
				require.Equal(t, stalledAnswerFallback, s.FinalAnswer)
				require.True(t, events[len(events)-1].Done)
			}
			if when == "already_cancelled" {
				require.Empty(t, events, "do not emit fallback text for a cancelled request")
			}
		})
	}
}

func TestSeparatedEmptyRetriesUseSharedStalledFinalizer(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	other := plainAnswerResponse("interlude")
	other.chunks[0].FinishReason = "other_non_stop"
	m := &mockChat{responses: []mockResponse{
		plainAnswerResponse(""),
		other,
		plainAnswerResponse(""),
		other,
		plainAnswerResponse(""),
	}}
	e := newTestEngine(t, m, withMaxIterations(10))
	done, settled := 0, 0
	e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		d := evt.Data.(event.AgentFinalAnswerData)
		if d.Content == stalledAnswerFallback && !d.Done {
			cancel()
		}
		if d.Done {
			done++
		}
		return nil
	})
	e.eventBus.On(event.EventAgentComplete, func(context.Context, event.Event) error { settled++; return nil })
	s, err := e.executeLoop(parent, &types.AgentState{}, "q", emptyMessages(), nil, "s", "m")
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, s.IsComplete)
	require.Empty(t, s.FinalAnswer)
	require.Zero(t, done)
	require.Equal(t, 1, settled)
	require.Equal(t, 5, m.callCount)
}
