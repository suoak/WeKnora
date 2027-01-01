package session

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type u1FailureReadbackMessages struct {
	*failureTerminalMessageService
	row     *types.Message
	readErr error
}

func (m *u1FailureReadbackMessages) GetMessageStreamAuth(context.Context, string, string) (*types.Message, error) {
	return m.row, m.readErr
}

func (*u1FailureReadbackMessages) UpdatePendingMessageEvidence(context.Context,
	string,
	string,
	types.References,
) error {
	return access.ErrForbidden
}

func (*u1FailureReadbackMessages) ClearMessageEvidence(context.Context, string, string) error {
	return access.ErrForbidden
}

func TestU1FailureAnalyticsAndCompletionRequireBoundReadback(t *testing.T) {
	for _, mode := range []string{"stored_cut", "wrong_binding", "read_failure"} {
		t.Run(mode, func(t *testing.T) {
			base := &failureTerminalMessageService{}
			stored := &types.Message{
				ID: "m", SessionID: "s", RequestID: "B", Role: "assistant", IsCompleted: true,
				Usage: &types.TokenUsage{TotalTokens: 7}, ExecutionContext: types.MessageExecutionContext{
					UsagePartial: true,
					ExecutionTerminal: &types.MessageExecutionTerminal{
						State: "failed", Code: "cancelled", RequestID: "B",
						Usage: &types.TokenUsage{TotalTokens: 7}, UsagePartial: true,
					},
				},
			}
			messages := &u1FailureReadbackMessages{failureTerminalMessageService: base, row: stored}
			if mode == "wrong_binding" {
				stored.RequestID = "A"
			}
			if mode == "read_failure" {
				messages.readErr = context.DeadlineExceeded
			}
			recorder := &failureUsageRecorder{messageService: base}
			h := &Handler{messageService: messages, usageAnalytics: recorder}
			ctx := context.WithValue(context.Background(), types.SessionTenantIDContextKey, uint64(1))
			msg := &types.Message{ID: "m", SessionID: "s", RequestID: "B", Role: "assistant"}
			stream := &sseStreamContext{assistantMessage: msg}
			frames := &capturingStreamManager{}
			handler := NewAgentStreamHandler(ctx,
				"s",
				"m",
				"B",
				1,
				time.Now(),
				msg,
				frames,
				event.NewEventBus(),
				nil,
				nil,
				nil)
			handler.streamContext, stream.streamHandler = stream, handler
			stream.setFailureTerminal(&types.MessageExecutionTerminal{State: "failed", Code: "execution_error"})
			cut := &types.AgentUsageSettlement{
				SessionID: "s", MessageID: "m", RequestID: "B", TurnID: 2,
				Usage: &types.TokenUsage{TotalTokens: 999},
			}
			require.NoError(t, handler.handleComplete(ctx, event.Event{Data: event.AgentCompleteData{
				MessageID: "m", UsageSettlement: cut, Usage: cut.Usage,
			}}))
			h.persistFailureTerminal(ctx, stream)
			if mode != "stored_cut" {
				require.Zero(t, recorder.calls)
				require.Error(t, handler.publishCompletion(ctx))
				require.Empty(t, frames.events)
				return
			}
			h.persistFailureTerminal(ctx, stream)
			require.Equal(t, 1, recorder.calls)
			require.Equal(t, 7, recorder.message.Usage.TotalTokens)
			require.True(t, recorder.message.ExecutionContext.UsagePartial)
			require.Equal(t, "cancelled", recorder.message.ExecutionContext.ExecutionTerminal.Code)
			require.NoError(t, handler.publishCompletion(ctx))
			require.Len(t, frames.events, 1)
			require.Equal(t, 7, frames.events[0].Usage.TotalTokens)
			require.True(t, frames.events[0].Data["usage_partial"].(bool))
		})
	}
}
