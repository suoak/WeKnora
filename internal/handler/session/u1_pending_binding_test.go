package session

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/agent"
	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/api"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type pendingUsageChat = chat.Chat

type pendingBoundUsageChat struct{ pendingUsageChat }

var _ chat.Chat = (*pendingBoundUsageChat)(nil)

func (*pendingBoundUsageChat) GetModelName() string { return "pending-bound-fixture" }
func (*pendingBoundUsageChat) GetModelID() string   { return "pending-bound-fixture" }
func (*pendingBoundUsageChat) ChatStream(
	ctx context.Context, _ []chat.Message, _ *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	api.ArmParsedUsage(ctx)
	api.PublishParsedUsage(ctx, types.TokenUsage{TotalTokens: 7}, true)
	frames := make(chan types.StreamResponse, 1)
	frames <- types.StreamResponse{
		ResponseType: types.ResponseTypeAnswer,
		Content:      "next task",
		Done:         true,
		FinishReason: "stop",
	}
	close(frames)
	return frames, nil
}

func TestU1PendingHandoffRealExecuteBindsSuccessorRequest(t *testing.T) {
	h, root, previous, source, _, _, _ := pendingLifecycleFixture(t, "bound_execute")
	root = context.WithValue(root, types.RequestIDContextKey, previous.requestID)
	parent, cancel := context.WithCancel(root)
	defer cancel()
	previous.ctx = parent
	source.assistantMessage.ExecutionContext.UsagePartial = true
	follow := h.finishAgentQATurn(parent, previous, source)
	require.NotNil(t, follow)
	defer follow.pendingHandoffCancel()
	require.NotEqual(t, previous.requestID, follow.requestID)
	rid, ok := types.RequestIDFromContext(follow.ctx)
	require.True(t, ok)
	require.Equal(t, follow.requestID, rid)
	require.False(t, follow.assistantMessage.ExecutionContext.UsagePartial)
	require.Nil(t, follow.assistantMessage.ExecutionContext.ExecutionTerminal)
	bus := event.NewEventBus()
	handler := NewAgentStreamHandler(follow.ctx, follow.sessionID, follow.assistantMessage.ID, follow.requestID, 1,
		time.Now(), follow.assistantMessage, &capturingStreamManager{}, bus, nil, nil, nil)
	wrong := &types.AgentUsageSettlement{
		SessionID: follow.sessionID, MessageID: follow.assistantMessage.ID,
		RequestID: previous.requestID, TurnID: 1, Usage: &types.TokenUsage{TotalTokens: 999},
	}
	require.NoError(t, handler.handleComplete(follow.ctx, event.Event{Data: event.AgentCompleteData{
		MessageID: follow.assistantMessage.ID, UsageSettlement: wrong, Usage: wrong.Usage,
	}}))
	require.Nil(t, handler.usageSettlement)
	require.False(t, follow.assistantMessage.IsCompleted, "wrong-bound completion cannot finish the successor")
	handler.Subscribe()
	engine := agent.NewAgentEngine(&types.AgentConfig{MaxIterations: 2}, &pendingBoundUsageChat{},
		agenttools.NewToolRegistry(), bus, nil, nil, follow.sessionID, "")
	_, err := engine.Execute(follow.ctx, follow.sessionID, follow.assistantMessage.ID, follow.query, nil)
	require.NoError(t, err)
	require.NotNil(t, handler.usageSettlement, "real Execute must publish the successor's Cut")
	require.True(t, handler.usageSettlement.Matches(follow.sessionID, follow.assistantMessage.ID, follow.requestID))
	require.Equal(t, 7, follow.assistantMessage.Usage.TotalTokens)
	require.False(t, follow.assistantMessage.ExecutionContext.UsagePartial)
	cancel()
	<-follow.ctx.Done()
	require.ErrorIs(t, follow.ctx.Err(), context.Canceled, "rebinding identity retains the parent cancellation chain")
}
