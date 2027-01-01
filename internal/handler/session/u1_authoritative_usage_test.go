package session

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestU1FinalCutOverridesOldFailureUsageWithoutChangingCause(t *testing.T) {
	ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(42))
	ctx = context.WithValue(ctx, types.SessionTenantIDContextKey, uint64(42))
	messages := &failureTerminalMessageService{}
	recorder := &failureUsageRecorder{messageService: messages}
	h := &Handler{messageService: messages, usageAnalytics: recorder}
	msg := &types.Message{ID: "m", SessionID: "s", RequestID: "r", Role: "assistant", AgentID: "agent"}
	stream := &sseStreamContext{assistantMessage: msg}
	stream.streamHandler = NewAgentStreamHandler(ctx,
		"s",
		"m",
		"r",
		42,
		time.Now(),
		msg,
		&capturingStreamManager{},
		event.NewEventBus(),
		nil,
		nil,
		nil)
	stream.streamHandler.streamContext = stream
	// Deliberately larger and incorrect old accounting; magnitude must not
	// make it authoritative over the bound final cut.
	old := &types.MessageExecutionTerminal{
		State:      "failed",
		Code:       "access_denied",
		Stage:      "agent_execution",
		StopReason: "access_denied",
		Usage: &types.TokenUsage{
			TotalTokens: 999999,
		},
	}
	stream.setFailureTerminal(old)
	stream.streamHandler.failureTerminal = types.CloneMessageExecutionTerminal(old)
	cut := &types.AgentUsageSettlement{
		SessionID: "s", MessageID: "m", RequestID: "r", TurnID: 1,
		Usage: &types.TokenUsage{
			PromptTokens:     147094,
			CompletionTokens: 1089,
			TotalTokens:      148183,
			CacheReadTokens:  98048,
		},
		Partial: true,
	}
	err := stream.streamHandler.handleComplete(ctx,
		event.Event{
			Type: event.EventAgentComplete,
			Data: event.AgentCompleteData{
				MessageID: "m", Usage: cut.Usage, UsageSettlement: cut,
				Failure: &types.MessageExecutionTerminal{
					State:        "failed",
					Code:         "deadline_exceeded",
					Stage:        "agent_execution",
					Usage:        cut.Usage,
					UsagePartial: true,
				},
			},
		})
	require.NoError(t, err)
	other := types.CloneAgentUsageSettlement(cut)
	other.TurnID = 2
	other.Usage = &types.TokenUsage{TotalTokens: 2222222}
	require.NoError(t,
		stream.streamHandler.handleComplete(ctx,
			event.Event{
				Type: event.EventAgentComplete,
				Data: event.AgentCompleteData{
					MessageID: "m", Usage: other.Usage, UsageSettlement: other,
					Failure: &types.MessageExecutionTerminal{State: "failed", Code: "execution_error"},
				},
			}))
	require.NoError(t,
		stream.streamHandler.handleError(ctx,
			event.Event{
				Data: event.ErrorData{
					ErrorCode: "execution_error",
					Stage:     "agent_execution",
				},
			}))
	require.Equal(t, 148183, stream.streamHandler.failureTerminal.Usage.TotalTokens)
	require.True(t, stream.streamHandler.failureTerminal.UsagePartial)
	require.Equal(t, "access_denied", stream.streamHandler.failureTerminal.Code)
	wire := buildStreamResponse(*stream.streamHandler.completionEvent, "r")
	require.Equal(t, 148183, wire.Usage.TotalTokens)
	require.Equal(t, 98048, wire.Data["usage"].(*types.TokenUsage).CacheReadTokens)
	require.Equal(t, "access_denied", wire.Data["failure"].(*types.MessageExecutionTerminal).Code)
	require.True(t, wire.Data["usage_partial"].(bool))
	require.Equal(t,
		uint64(1),
		stream.streamHandler.usageSettlement.TurnID,
		"completion from another turn must not replace bound authority")
	// A stale seal/legacy value arriving after completion must still not own
	// accounting during the final persistence merge.
	stream.streamHandler.failureTerminal.Usage = &types.TokenUsage{TotalTokens: 999999}
	msg.Usage = &types.TokenUsage{TotalTokens: 666666}
	h.persistFailureTerminal(ctx, stream)
	h.persistFailureTerminal(ctx, stream)
	var terminal types.MessageExecutionTerminal
	require.NoError(t, json.Unmarshal(messages.lastPayload, &terminal))
	require.Equal(t, "access_denied", terminal.Code)
	require.Equal(t, 148183, terminal.Usage.TotalTokens)
	require.Equal(t, 98048, terminal.Usage.CacheReadTokens)
	require.True(t, terminal.UsagePartial)
	require.False(t, terminal.UsageComplete)
	require.Equal(t, 1, recorder.calls, "reuse existing failure analytics guard; no second event")
	require.Equal(t, 148183, recorder.message.Usage.TotalTokens)
}

func TestU1SettlementIdentityAndNilPartial(t *testing.T) {
	cut := &types.AgentUsageSettlement{SessionID: "s", MessageID: "m", RequestID: "r", TurnID: 1, Partial: true}
	require.True(t, cut.Matches("s", "m", "r"))
	require.False(t, cut.Matches("other", "m", "r"))
	require.False(t, cut.Matches("s", "m", "other"))
	require.False(t, cut.Matches("s", "other", "r"))
	term := types.NormalizeMessageExecutionTerminal(&types.MessageExecutionTerminal{
		State:        "failed",
		Code:         "cancelled",
		UsagePartial: true,
	})
	require.Nil(t, term.Usage)
	require.True(t, term.UsagePartial)
	require.False(t, term.UsageComplete)
}
