package session

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/api"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type u1ExitTenantQA struct {
	*pendingLifecycleSession
	allowCut <-chan struct{}
}

func (s *u1ExitTenantQA) AgentQA(ctx context.Context, qa *types.QARequest, bus *event.EventBus) error {
	s.calls.Add(1)
	s.entered <- ctx
	defer close(s.finished)
	rid, _ := types.RequestIDFromContext(ctx)
	book := api.NewUsageBook(api.UsageIdentity{
		SessionID: qa.Session.ID,
		MessageID: qa.AssistantMessageID,
		RequestID: rid,
	},
		types.TokenUsage{})
	call, err := book.Begin()
	if err != nil {
		return err
	}
	parsed := api.WithUsageCall(ctx, call)
	api.ArmParsedUsage(parsed)
	api.PublishParsedUsage(parsed, types.TokenUsage{TotalTokens: 7, CacheReadTokens: 3}, false)
	<-s.allowCut // Test barrier: Stop must be able to persist without waiting for Cut.
	v := book.Cut()
	cut := &types.AgentUsageSettlement{
		SessionID: v.Identity.SessionID, MessageID: v.Identity.MessageID,
		RequestID: v.Identity.RequestID, TurnID: v.Identity.TurnID, Usage: &v.Usage, Partial: v.Partial,
	}
	if err := bus.Emit(ctx, event.Event{Type: event.EventAgentComplete, Data: event.AgentCompleteData{
		MessageID: qa.AssistantMessageID, UsageSettlement: cut, Usage: cut.Usage,
		Failure: &types.MessageExecutionTerminal{
			State:      "failed",
			Code:       "cancelled",
			Stage:      "agent_execution",
			StopReason: "parent_cancelled",
		},
	}}); err != nil {
		return err
	}
	if err := bus.Emit(ctx, event.Event{Type: event.EventError, Data: event.ErrorData{
		ErrorCode: "cancelled", Stage: "agent_execution", StopReason: "parent_cancelled",
	}}); err != nil {
		return err
	}
	api.PublishParsedUsage(parsed, types.TokenUsage{TotalTokens: 999}, true)
	return context.Canceled
}

func TestU1AgentQAExitUsesOwnedTenantWithoutSessionHintPostgres(t *testing.T) {
	for _, order := range []string{"stop_before_cut", "cut_before_stop"} {
		t.Run(order, func(t *testing.T) {
			db := openFailureTerminalPostgres(t)
			h, root, previous, source, _, queue, sessions := pendingLifecycleFixture(t, "exit_tenant")
			require.Nil(t, root.Value(types.SessionTenantIDContextKey), "do not inject the key missing in production")
			root = context.WithValue(root, types.RequestIDContextKey, previous.requestID)
			follow := h.finishAgentQATurn(root, previous, source)
			require.NotNil(t, follow)
			require.Nil(t, follow.ctx.Value(types.SessionTenantIDContextKey))
			seedBoundPendingFailureFixture(t, db, sessions.row, source.assistantMessage, follow.assistantMessage)
			userID, targetID, requestID := follow.pendingLifecycleKey.IDs()
			require.Equal(t, userID, follow.userMessageID)
			require.Equal(t, targetID, follow.assistantMessage.ID)
			require.Equal(t, requestID, follow.requestID)
			liveID, liveRequest, err := queue.GetLiveRun(root, "s")
			require.NoError(t, err)
			require.Equal(t, source.assistantMessage.ID, liveID)
			require.Equal(t, previous.requestID, liveRequest)
			svc := service.NewMessageService(repository.NewMessageRepository(db),
				repository.NewSessionRepository(db),
				nil,
				nil,
				nil,
				nil,
				nil,
				nil)
			h.messageService = svc
			h.usageAnalytics = service.NewUsageAnalyticsService(repository.NewUsageAnalyticsRepository(db))
			allowCut := make(chan struct{})
			released := false
			started := false
			h.sessionService = &u1ExitTenantQA{pendingLifecycleSession: sessions, allowCut: allowCut}
			t.Cleanup(func() {
				if !released {
					close(allowCut)
				}
				if started {
					select {
					case <-follow.ctx.Done():
					case <-time.After(10 * time.Second):
						follow.pendingHandoffCancel()
					}
				} else {
					follow.pendingHandoffCancel()
				}
			})
			h.startSteerFollowUp(root, follow) // Real setupSSEStream, AgentQA call and exit defer.
			started = true
			select {
			case entered := <-sessions.entered:
				require.Nil(t, entered.Value(types.SessionTenantIDContextKey))
			case <-time.After(10 * time.Second):
				t.Fatal("production executeQA did not enter AgentQA")
			}
			// Start has transferred the live marker, and AgentQA is still blocked on allowCut.
			liveID, liveRequest, err = queue.GetLiveRun(root, "s")
			require.NoError(t, err)
			require.Equal(t, targetID, liveID)
			require.Equal(t, requestID, liveRequest)
			if order == "cut_before_stop" {
				close(allowCut)
				released = true
				waitForPendingExitSignal(t, follow.ctx.Done(), "real AgentQA exit defer")
			}
			response := pendingLifecycleHTTP(root, t, h, http.MethodPost, "/sessions/s/stop", `{"message_id":"m"}`)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			if order == "stop_before_cut" {
				var stopped types.Message
				require.NoError(t, db.First(&stopped, "id = ?", follow.assistantMessage.ID).Error)
				require.True(t, stopped.IsCompleted)
				require.Equal(t, "cancelled", stopped.ExecutionContext.ExecutionTerminal.Code)
				require.Zero(t, countFailureAnalytics(t, db, stopped.ID))
				close(allowCut)
				released = true
				waitForPendingExitSignal(t, follow.ctx.Done(), "real AgentQA exit after Stop")
			}
			require.EqualValues(t, 1, sessions.calls.Load())
			msg := follow.assistantMessage
			stored, err := svc.GetMessage(root, "s", msg.ID)
			require.NoError(t, err)
			require.NotNil(t, stored.Usage)
			require.Equal(t, 7, stored.Usage.TotalTokens)
			require.True(t, stored.ExecutionContext.UsagePartial)
			require.False(t, stored.ExecutionContext.ExecutionTerminal.UsageComplete)
			require.Equal(t, stored.Usage, msg.Usage)
			require.EqualValues(t, 1, countFailureAnalytics(t, db, msg.ID))
			var usage types.ModelUsageEvent
			require.NoError(t, db.First(&usage, "event_key = ?", "message:"+msg.ID).Error)
			require.Equal(t, sessions.row.TenantID, usage.TenantID)
			require.EqualValues(t, stored.Usage.TotalTokens, usage.TotalTokens)
			require.Equal(t, msg.RequestID, usage.RequestID)
			frames, _, err := queue.GetEvents(root, "s", msg.ID, 0)
			require.NoError(t, err)
			for _, frame := range frames {
				require.NotEqual(t, types.ResponseTypeComplete, frame.Type, "failed exit never calls publishCompletion")
			}
			before, err := json.Marshal(stored)
			require.NoError(t, err)
			wrong := &types.AgentUsageSettlement{
				SessionID: "s",
				MessageID: msg.ID,
				RequestID: "other-request",
				TurnID:    9,
				Usage: &types.TokenUsage{
					TotalTokens: 999,
				},
			}
			require.NoError(t,
				follow.streamCtx.streamHandler.handleComplete(root,
					event.Event{
						Data: event.AgentCompleteData{
							MessageID:       msg.ID,
							UsageSettlement: wrong,
						},
					}))
			h.completeStreamAssistantMessage(root, follow.streamCtx, "", "")
			h.completeStreamAssistantMessage(root, follow.streamCtx, "", "")
			after, err := svc.GetMessage(root, "s", msg.ID)
			require.NoError(t, err)
			raw, err := json.Marshal(after)
			require.NoError(t, err)
			require.JSONEq(t, string(before), string(raw))
			require.EqualValues(t, 1, countFailureAnalytics(t, db, msg.ID))
		})
	}
}
