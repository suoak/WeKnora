package session

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/agent"
	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/application/access"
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
	// Handler admission resolves workspaces. Production AgentQA then builds
	// the exact read scope before Execute; this direct-engine fixture must
	// supply that same live-validated service boundary rather than erase it.
	_, strict, scopeErr := access.WebKnowledgeReadScopeFromContext(follow.ctx)
	require.True(t, strict)
	require.ErrorIs(t, scopeErr, access.ErrForbidden, "workspace admission alone is not a knowledge read scope")
	workspaces, err := access.WebWorkspaceAccessFromContext(follow.ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"kb-b1"}, follow.knowledgeScope.KnowledgeBaseIDs)
	kbs, err := h.knowledgebaseService.GetKnowledgeBasesByIDsOnly(
		follow.ctx, follow.knowledgeScope.KnowledgeBaseIDs)
	require.NoError(t, err)
	require.Len(t, kbs, 1)
	readScope, err := access.NewWebKnowledgeReadScope(follow.ctx, workspaces, kbs,
		h.knowledgebaseService, nil, h.knowledgeService)
	require.NoError(t, err)
	executionCtx, err := readScope.Context(follow.ctx)
	require.NoError(t, err)
	activeScope, strict, err := access.WebKnowledgeReadScopeFromContext(executionCtx)
	require.NoError(t, err)
	require.True(t, strict)
	require.Same(t, readScope, activeScope)
	require.Equal(t, []string{"kb-b1"}, readScope.KnowledgeBaseIDs())
	executionRID, ok := types.RequestIDFromContext(executionCtx)
	require.True(t, ok)
	require.Equal(t, rid, executionRID)
	require.NoError(t, readScope.ValidateOutput(executionCtx))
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
	_, err = engine.Execute(executionCtx, follow.sessionID, follow.assistantMessage.ID, follow.query, nil)
	require.NoError(t, err)
	require.NotNil(t, handler.usageSettlement, "real Execute must publish the successor's Cut")
	require.True(t, handler.usageSettlement.Matches(follow.sessionID, follow.assistantMessage.ID, follow.requestID))
	require.Equal(t, 7, follow.assistantMessage.Usage.TotalTokens)
	require.False(t, follow.assistantMessage.ExecutionContext.UsagePartial)
	h.webWorkspaceAccess.Users.(*webScopeUsers).users["user-a"].IsActive = false
	require.ErrorIs(t, readScope.ValidateOutput(executionCtx), access.ErrForbidden,
		"a fixture-installed read scope still rejects live revocation")
	cancel()
	<-follow.ctx.Done()
	require.ErrorIs(t, follow.ctx.Err(), context.Canceled, "rebinding identity retains the parent cancellation chain")
	require.ErrorIs(t, executionCtx.Err(), context.Canceled, "the service read scope retains parent cancellation")
}
