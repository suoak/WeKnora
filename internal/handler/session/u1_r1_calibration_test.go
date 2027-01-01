package session

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestU1R1ScaleOnlySurvivesHandlerCompletion(t *testing.T) {
	ctx := context.Background()
	msg := &types.Message{ID: "m", SessionID: "s", RequestID: "raw\tID", Role: "assistant"}
	h := NewAgentStreamHandler(ctx,
		"s",
		"m",
		msg.RequestID,
		1,
		time.Now(),
		msg,
		&capturingStreamManager{},
		event.NewEventBus(),
		nil,
		nil,
		nil)
	cut := &types.AgentUsageSettlement{
		SessionID: "s",
		MessageID: "m",
		RequestID: msg.RequestID,
		TurnID:    1,
		Usage: &types.TokenUsage{
			ContextTokenScale: 0.7,
		},
		Partial: true,
	}
	require.NoError(t,
		h.handleComplete(ctx,
			event.Event{
				Data: event.AgentCompleteData{
					MessageID:       "m",
					Usage:           cut.Usage,
					UsageSettlement: cut,
				},
			}))
	require.Equal(t, 0.7, msg.Usage.ContextTokenScale)
	require.Nil(t, types.NormalizeTerminalUsage(msg.Usage), "calibration is not a zero-token event")
	require.True(t, msg.ExecutionContext.UsagePartial)
	require.Equal(t, 0.7, buildStreamResponse(*h.completionEvent, msg.RequestID).Usage.ContextTokenScale)
	// A repeated same-turn event also cannot replace the first cut or append content.
	cut.Usage.ContextTokenScale = 0.2
	require.NoError(t,
		h.handleComplete(ctx,
			event.Event{
				Data: event.AgentCompleteData{
					MessageID:       "m",
					FinalAnswer:     "duplicate",
					UsageSettlement: cut,
				},
			}))
	require.Equal(t, 0.7, msg.Usage.ContextTokenScale)
	require.Empty(t, msg.Content)
	require.NoError(t, (&AgentStreamHandler{}).handleComplete(ctx, event.Event{Data: event.AgentCompleteData{}}))
}
