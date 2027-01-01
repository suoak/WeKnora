package session

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// Requires the existing explicitly supplied isolated PostgreSQL test DSN.
// This is executable test text, never permission to point it at production.
func TestU1R1HandlerServiceDBAnalyticsAndSSEShareFirstCut(t *testing.T) {
	db := openFailureTerminalPostgres(t)
	ctx := types.WithPrincipal(types.WithCaller(context.Background(),
		types.Caller{
			TenantID: 1,
			UserID:   "user-a",
			Role:     types.TenantRoleOwner,
		}),
		types.Principal{
			Type: types.PrincipalWebUser,
			ID:   "user-a",
		})
	ctx = context.WithValue(ctx, types.TenantIDContextKey, uint64(1))
	ctx = context.WithValue(ctx, types.UserIDContextKey, "user-a")
	ctx = context.WithValue(ctx, types.SessionTenantIDContextKey, uint64(1))
	session := &types.Session{ID: "u1-r1-e2e", TenantID: 1, UserID: "user-a", Title: "fixture"}
	require.NoError(t, db.Create(session).Error)
	svc := service.NewMessageService(repository.NewMessageRepository(db),
		repository.NewSessionRepository(db),
		nil,
		nil,
		nil,
		nil,
		nil,
		nil)
	analytics := service.NewUsageAnalyticsService(repository.NewUsageAnalyticsRepository(db))
	h := &Handler{messageService: svc, usageAnalytics: analytics}
	for _, name := range []string{"reported", "unknown", "scale-only"} {
		t.Run(name, func(t *testing.T) {
			msg := createSealedFailureMessage(ctx, t, db, session, "u1-r1-"+name)
			// Simulate a pre-finalizer partial save with stale accounting, no terminal.
			require.NoError(t,
				db.Model(&types.Message{}).Where("id = ?",
					msg.ID).Update("usage",
					&types.TokenUsage{
						TotalTokens: 999999,
					}).Error)
			cut := &types.AgentUsageSettlement{
				SessionID: session.ID,
				MessageID: msg.ID,
				RequestID: msg.RequestID,
				TurnID:    1,
				Partial:   true,
			}
			if name == "reported" {
				cut.Usage = &types.TokenUsage{
					PromptTokens:     147094,
					CompletionTokens: 1089,
					TotalTokens:      148183,
					CacheReadTokens:  98048,
				}
			}
			if name == "scale-only" {
				cut.Usage = &types.TokenUsage{ContextTokenScale: 0.7}
			}
			stream := &sseStreamContext{assistantMessage: msg}
			streams := &capturingStreamManager{}
			handler := NewAgentStreamHandler(ctx,
				session.ID,
				msg.ID,
				msg.RequestID,
				1,
				time.Now(),
				msg,
				streams,
				event.NewEventBus(),
				nil,
				nil,
				nil)
			stream.streamHandler = handler
			handler.streamContext = stream
			stream.setFailureTerminal(&types.MessageExecutionTerminal{
				State:      "failed",
				Code:       "access_denied",
				Stage:      "agent_execution",
				StopReason: "access_denied",
				Usage: &types.TokenUsage{
					TotalTokens: 888888,
				},
			})
			require.NoError(t,
				handler.handleComplete(ctx,
					event.Event{
						Data: event.AgentCompleteData{
							MessageID:       msg.ID,
							UsageSettlement: cut,
							Usage:           cut.Usage,
							Failure: &types.MessageExecutionTerminal{
								State: "failed",
								Code:  "deadline_exceeded",
								Stage: "agent_execution",
							},
						},
					}))
			// Repeat and another turn are no-ops before persistence and completion SSE.
			other := types.CloneAgentUsageSettlement(cut)
			other.TurnID = 2
			other.Usage = &types.TokenUsage{TotalTokens: 2222222}
			require.NoError(t,
				handler.handleComplete(ctx,
					event.Event{
						Data: event.AgentCompleteData{
							MessageID:       msg.ID,
							Usage:           other.Usage,
							UsageSettlement: other,
							Failure: &types.MessageExecutionTerminal{
								State: "failed",
								Code:  "execution_error",
							},
						},
					}))
			require.NoError(t,
				handler.handleError(ctx,
					event.Event{
						Data: event.ErrorData{
							ErrorCode: "execution_error",
							Stage:     "agent_execution",
						},
					}))
			h.persistFailureTerminal(ctx, stream)
			h.persistFailureTerminal(ctx, stream)
			require.NoError(t, handler.publishCompletion(ctx))
			var stored types.Message
			require.NoError(t, db.First(&stored, "id = ?", msg.ID).Error)
			require.Equal(t, "access_denied", stored.ExecutionContext.ExecutionTerminal.Code)
			require.True(t, stored.ExecutionContext.UsagePartial)
			require.True(t, stored.ExecutionContext.ExecutionTerminal.UsagePartial)
			require.Equal(t, types.NormalizeTerminalUsage(msg.Usage), stored.ExecutionContext.ExecutionTerminal.Usage)
			require.Equal(t, msg.Usage, stored.Usage)
			var completion *types.StreamResponse
			for _, evt := range streams.events {
				if evt.Type == types.ResponseTypeComplete {
					completion = buildStreamResponse(evt, msg.RequestID)
				}
			}
			require.NotNil(t, completion)
			require.Equal(t, stored.Usage, completion.Usage)
			require.Equal(t, "access_denied", completion.Data["failure"].(*types.MessageExecutionTerminal).Code)
			require.True(t, completion.Data["usage_partial"].(bool))
			if name == "reported" {
				require.Equal(t, int64(1), countFailureAnalytics(t, db, msg.ID))
				var usage types.ModelUsageEvent
				require.NoError(t, db.First(&usage, "event_key = ?", "message:"+msg.ID).Error)
				require.EqualValues(t, stored.Usage.TotalTokens, usage.TotalTokens)
				require.EqualValues(t, 98048, usage.CacheReadTokens)
				require.Equal(t, msg.RequestID, usage.RequestID)
			} else {
				require.Zero(t, countFailureAnalytics(t, db, msg.ID))
				require.Nil(t, stored.ExecutionContext.ExecutionTerminal.Usage)
			}
			// Duplicate after publish cannot manufacture a second completion or DB change.
			before, err := json.Marshal(stored)
			require.NoError(t, err)
			require.NoError(t,
				handler.handleComplete(ctx,
					event.Event{
						Data: event.AgentCompleteData{
							MessageID:       msg.ID,
							UsageSettlement: other,
						},
					}))
			require.Nil(t, handler.completionEvent)
			var after types.Message
			require.NoError(t, db.First(&after, "id = ?", msg.ID).Error)
			raw, err := json.Marshal(after)
			require.NoError(t, err)
			require.JSONEq(t, string(before), string(raw))
		})
	}
}
