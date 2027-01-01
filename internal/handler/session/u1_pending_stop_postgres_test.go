package session

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/api"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

// Both orders use the real HTTP Stop, service, row-locking repository and
// analytics. Channels order the Stop transaction and Cut without sleeps.
func TestU1PendingHTTPStopAndCutShareDurableUsage(t *testing.T) {
	for _, order := range []string{"stop_before_cut", "cut_before_stop"} {
		t.Run(order, func(t *testing.T) {
			db := openFailureTerminalPostgres(t)
			h, root, previous, source, _, queue, sessions := pendingLifecycleFixture(t, "stop_cut")
			root = context.WithValue(root, types.RequestIDContextKey, previous.requestID)
			require.Nil(t, root.Value(types.SessionTenantIDContextKey))
			follow := h.finishAgentQATurn(root, previous, source)
			require.NotNil(t, follow)
			defer follow.pendingHandoffCancel()
			require.NoError(t, h.issuePendingStartup(follow.ctx, follow, follow.buildQARequest()))
			seedBoundPendingFailureFixture(t, db, sessions.row, source.assistantMessage, follow.assistantMessage)
			userID, targetID, requestID := follow.pendingLifecycleKey.IDs()
			require.Equal(t, userID, follow.userMessageID)
			require.Equal(t, targetID, follow.assistantMessage.ID)
			require.Equal(t, requestID, follow.requestID)
			liveID, liveRequest, err := queue.GetLiveRun(root, "s")
			require.NoError(t, err)
			require.Equal(t, targetID, liveID)
			require.Equal(t, requestID, liveRequest)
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
			msg := follow.assistantMessage
			stream := &sseStreamContext{
				assistantMessage:  msg,
				proofSealed:       true,
				analyticsTenantID: follow.session.TenantID,
			}
			frames := &capturingStreamManager{}
			handler := NewAgentStreamHandler(follow.ctx,
				"s",
				msg.ID,
				msg.RequestID,
				1,
				time.Now(),
				msg,
				frames,
				event.NewEventBus(),
				nil,
				nil,
				nil)
			handler.streamContext, stream.streamHandler = stream, handler
			stream.setFailureTerminal(&types.MessageExecutionTerminal{
				State:      "failed",
				Code:       "cancelled",
				Stage:      "agent_execution",
				StopReason: "parent_cancelled",
			})
			book := api.NewUsageBook(api.UsageIdentity{
				SessionID: "s",
				MessageID: msg.ID,
				RequestID: msg.RequestID,
			},
				types.TokenUsage{})
			call, err := book.Begin()
			require.NoError(t, err)
			parsed := api.WithUsageCall(follow.ctx, call)
			api.ArmParsedUsage(parsed)
			api.PublishParsedUsage(parsed, types.TokenUsage{TotalTokens: 7, CacheReadTokens: 3}, false)
			allowCut, cutDone := make(chan struct{}), make(chan error, 1)
			released, joined := false, false
			t.Cleanup(func() {
				if !released {
					close(allowCut)
				}
				if !joined {
					<-cutDone
				}
			})
			go func() {
				<-allowCut
				view := book.Cut()
				cut := &types.AgentUsageSettlement{
					SessionID: view.Identity.SessionID, MessageID: view.Identity.MessageID,
					RequestID: view.Identity.RequestID,
					TurnID:    view.Identity.TurnID,
					Usage:     &view.Usage,
					Partial:   view.Partial,
				}
				err := handler.handleComplete(follow.ctx, event.Event{Data: event.AgentCompleteData{
					MessageID:       msg.ID,
					UsageSettlement: cut, Usage: cut.Usage, Failure: &types.MessageExecutionTerminal{
						State:      "failed",
						Code:       "cancelled",
						Stage:      "agent_execution",
						StopReason: "parent_cancelled",
					},
				}})
				if err == nil {
					// The producer error seal also runs before normal failure persistence.
					err = svc.(interfaces.MessageStreamEvidenceService).ClearMessageEvidence(root, "s", msg.ID)
				}
				if err == nil {
					h.persistFailureTerminal(root, stream)
				}
				cutDone <- err
			}()
			if order == "cut_before_stop" {
				close(allowCut)
				released = true
				err = <-cutDone
				joined = true
				require.NoError(t, err)
			}
			response := pendingLifecycleHTTP(root, t, h, http.MethodPost, "/sessions/s/stop", `{"message_id":"m"}`)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			if order == "stop_before_cut" {
				var stopped types.Message
				require.NoError(t, db.First(&stopped, "id = ?", msg.ID).Error)
				require.True(t, stopped.IsCompleted, "Stop is durable before Cut is allowed")
				require.Equal(t, "cancelled", stopped.ExecutionContext.ExecutionTerminal.Code)
				require.Zero(t, countFailureAnalytics(t, db, msg.ID))
				close(allowCut)
				released = true
				err = <-cutDone
				joined = true
				require.NoError(t, err)
			}
			api.PublishParsedUsage(parsed, types.TokenUsage{TotalTokens: 999}, true)
			require.Equal(t, 7, book.Cut().Usage.TotalTokens, "late parser snapshots cannot change Cut")
			h.persistFailureTerminal(root, stream)
			var history types.Message
			require.NoError(t, db.First(&history, "id = ?", msg.ID).Error)
			require.Equal(t, 7, history.Usage.TotalTokens)
			require.Equal(t, history.Usage, msg.Usage)
			require.True(t, history.ExecutionContext.UsagePartial)
			require.True(t, history.ExecutionContext.ExecutionTerminal.UsagePartial)
			require.False(t, history.ExecutionContext.ExecutionTerminal.UsageComplete)
			require.Equal(t, "cancelled", history.ExecutionContext.ExecutionTerminal.Code)
			require.Empty(t, history.Content)
			require.Empty(t, history.KnowledgeReferences)
			require.False(t, history.ExecutionContext.KnowledgeEvidenceVerified)
			read, err := svc.GetMessage(root, "s", msg.ID)
			require.NoError(t, err)
			require.Equal(t, history.Usage, read.Usage, "history and analytics use the same durable fact")
			require.EqualValues(t, 1, countFailureAnalytics(t, db, msg.ID))
			var usage types.ModelUsageEvent
			require.NoError(t, db.First(&usage, "event_key = ?", "message:"+msg.ID).Error)
			require.EqualValues(t, 7, usage.TotalTokens)
			retryMessage := history
			retryStream := &sseStreamContext{
				assistantMessage:  &retryMessage,
				analyticsTenantID: follow.session.TenantID,
			}
			retryStream.setFailureTerminal(history.ExecutionContext.ExecutionTerminal)
			h.persistFailureTerminal(root, retryStream)
			require.EqualValues(t,
				1,
				countFailureAnalytics(t,
					db,
					msg.ID),
				"another stream retry cannot create another analytics row")
			for _, frame := range frames.events {
				require.NotEqual(t,
					types.ResponseTypeComplete,
					frame.Type,
					"failed persistence path does not publish completion")
			}
			before, err := json.Marshal(history)
			require.NoError(t, err)
			wrong := &types.AgentUsageSettlement{
				SessionID: "s",
				MessageID: msg.ID,
				RequestID: "A",
				TurnID:    99,
				Usage: &types.TokenUsage{
					TotalTokens: 999,
				},
			}
			require.NoError(t,
				handler.handleComplete(root,
					event.Event{
						Data: event.AgentCompleteData{
							MessageID:       msg.ID,
							UsageSettlement: wrong,
						},
					}))
			h.persistFailureTerminal(root, stream)
			var after types.Message
			require.NoError(t, db.First(&after, "id = ?", msg.ID).Error)
			raw, err := json.Marshal(after)
			require.NoError(t, err)
			require.JSONEq(t, string(before), string(raw))
			require.EqualValues(t, 1, countFailureAnalytics(t, db, msg.ID))
			require.ErrorIs(t,
				svc.(interfaces.MessageStreamEvidenceService).UpdatePendingMessageEvidence(root,
					"s",
					msg.ID,
					types.References{}),
				access.ErrForbidden)
			_, err = queue.LookupPendingInput(root, "s")
			require.NoError(t, err)
		})
	}
}
