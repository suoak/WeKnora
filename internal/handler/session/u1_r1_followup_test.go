package session

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/api"
	"github.com/Tencent/WeKnora/internal/stream"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

func TestU1R1RealSteerFollowUpUsesNewRequestAndResetsTerminal(t *testing.T) {
	ctx := context.WithValue(webPrincipalContext("user-a",
		1,
		types.TenantRoleOwner),
		types.RequestIDContextKey,
		"req-A")
	mgr := stream.NewMemoryStreamManager()
	require.NoError(t, mgr.SetLiveRun(ctx, "sess-1", "assist-A", "req-A"))
	require.NoError(t,
		mgr.AppendSteerEvents(ctx,
			"sess-1",
			"assist-A",
			[]interfaces.StreamEvent{
				steerEventWithDelivery("after-1",
					"next",
					steerDeliveryAfter),
			}))
	h, _ := webScopeFixture()
	h.sessionService = &steerOwnedSessionStub{}
	h.messageService = &steerPersistingMessageStub{}
	h.streamManager = mgr
	oldTerminal := &types.MessageExecutionTerminal{State: "failed", Code: "cancelled"}
	old := &types.Message{
		ID: "assist-A",
		ExecutionContext: types.MessageExecutionContext{
			UsagePartial:      true,
			ExecutionTerminal: oldTerminal,
		},
	}
	follow, ok := h.claimNextSteerFollowUp(ctx,
		&qaRequestContext{
			sessionID: "sess-1",
			session: &types.Session{
				ID: "sess-1",
			},
			requestID: "req-A",
			pendingHandoffCancel: func() {
				t.Error("old handoff invoked")
			},
			pendingLifecycleToken: "old-token",
			knowledgeScope: &types.KnowledgeScope{
				Mode: types.KnowledgeScopeModeCurrentWorkspace,
			},
		},
		&sseStreamContext{
			assistantMessage: old,
		})
	require.True(t, ok)
	require.Nil(t, follow.pendingHandoffCancel)
	require.Nil(t, follow.pendingLifecycleKey)
	require.Empty(t, follow.pendingLifecycleToken)
	rid, ok := types.RequestIDFromContext(follow.ctx)
	require.True(t, ok)
	require.NotEqual(t, "req-A", rid)
	require.Equal(t, follow.requestID, rid)
	require.Equal(t, rid, follow.assistantMessage.RequestID)
	require.False(t, follow.assistantMessage.ExecutionContext.UsagePartial)
	require.Nil(t, follow.assistantMessage.ExecutionContext.ExecutionTerminal)
	require.True(t, old.ExecutionContext.UsagePartial)
	require.Same(t, oldTerminal, old.ExecutionContext.ExecutionTerminal)
	// Use exactly the context inherited by executeLoop and the real snapshot book.
	book := api.NewUsageBook(api.UsageIdentity{
		SessionID: follow.sessionID,
		MessageID: follow.assistantMessage.ID,
		RequestID: rid,
	},
		types.TokenUsage{})
	call, err := book.Begin()
	require.NoError(t, err)
	parseCtx := api.WithUsageCall(follow.ctx, call)
	api.ArmParsedUsage(parseCtx)
	api.PublishParsedUsage(parseCtx, types.TokenUsage{TotalTokens: 100}, true)
	v := book.Cut()
	cut := &types.AgentUsageSettlement{
		SessionID: v.Identity.SessionID,
		MessageID: v.Identity.MessageID,
		RequestID: v.Identity.RequestID,
		TurnID:    v.Identity.TurnID,
		Usage:     &v.Usage,
		Partial:   v.Partial,
	}
	handler := NewAgentStreamHandler(follow.ctx,
		follow.sessionID,
		follow.assistantMessage.ID,
		follow.requestID,
		1,
		time.Now(),
		follow.assistantMessage,
		&capturingStreamManager{},
		event.NewEventBus(),
		nil,
		nil,
		nil)
	require.NoError(t,
		handler.handleComplete(follow.ctx,
			event.Event{
				Data: event.AgentCompleteData{
					MessageID:       follow.assistantMessage.ID,
					UsageSettlement: cut,
					Usage:           cut.Usage,
				},
			}))
	require.NotNil(t, handler.usageSettlement)
	require.False(t, follow.assistantMessage.ExecutionContext.UsagePartial)
	require.Equal(t, 100, follow.assistantMessage.Usage.TotalTokens)
}
