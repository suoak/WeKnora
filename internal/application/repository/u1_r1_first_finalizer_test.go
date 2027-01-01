package repository

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestU1R1RealFirstFailureFinalizerContract(t *testing.T) {
	userStatusBackends(t, func(t *testing.T, db *gorm.DB) {
		require.NoError(t, db.AutoMigrate(&types.Message{}, &types.MessageArtifactRecord{}))
		repo := NewMessageRepository(db).(*messageRepository)
		for _, name := range []string{
			"valid",
			"mismatch",
			"zero-turn",
			"nil-cut",
			"legacy",
			"unknown-partial",
			"scale-only",
			"rollback",
			"proof",
			"pending",
		} {
			t.Run(name, func(t *testing.T) {
				msg := &types.Message{
					SessionID:   "u1-" + name,
					RequestID:   "raw\trequest",
					Role:        "assistant",
					IsCompleted: true,
					Usage: &types.TokenUsage{
						TotalTokens: 999999,
					},
					ExecutionContext: types.MessageExecutionContext{
						KnowledgeScope: &types.KnowledgeScope{
							Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
						},
					},
				}
				if name == "proof" {
					msg.ExecutionContext.KnowledgeEvidenceVerified = true
				}
				if name == "pending" {
					msg.IsCompleted = false
				}
				require.NoError(t, db.Create(msg).Error)
				cut := &types.AgentUsageSettlement{
					SessionID: msg.SessionID,
					MessageID: msg.ID,
					RequestID: msg.RequestID,
					TurnID:    41,
					Partial:   true,
					Usage: &types.TokenUsage{
						PromptTokens:     147094,
						CompletionTokens: 1089,
						TotalTokens:      148183,
						CacheReadTokens:  98048,
					},
				}
				switch name {
				case "mismatch":
					cut.MessageID = "other"
				case "zero-turn":
					cut.TurnID = 0
				case "nil-cut":
					cut = nil
				case "unknown-partial":
					cut.Usage = nil
				case "scale-only":
					cut.Usage = &types.TokenUsage{ContextTokenScale: 0.7}
				}
				ctx := context.Background()
				if name != "legacy" {
					ctx = types.WithBoundFailureUsageCut(ctx, cut)
				}
				// Keep the finalizer's input cause unchanged; cut is never cause/auth proof.
				payload, err := json.Marshal(types.MessageExecutionTerminal{
					State:      "failed",
					Code:       "access_denied",
					Stage:      "agent_execution",
					StopReason: "access_denied",
					Usage: &types.TokenUsage{
						TotalTokens: 888888,
					},
				})
				require.NoError(t, err)
				if name == "rollback" {
					require.NoError(t,
						db.Callback().Update().Before("gorm:update").Register("u1_fail_update",
							func(tx *gorm.DB) {
								if tx.Statement.Table == "messages" {
									_ = tx.AddError(errors.New("injected write failure"))
								}
							}))
					defer func() { require.NoError(t, db.Callback().Update().Remove("u1_fail_update")) }()
				}
				err = repo.FinalizeMessageFailure(ctx, msg.SessionID, msg.ID, msg.RequestID, payload)
				denied := name == "mismatch" ||
					name == "zero-turn" ||
					name == "nil-cut" ||
					name == "proof" ||
					name == "pending"
				if denied {
					require.ErrorIs(t, err, access.ErrForbidden)
				} else if name == "rollback" {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
				var got types.Message
				require.NoError(t, db.First(&got, "id = ?", msg.ID).Error)
				if denied || name == "rollback" {
					require.Nil(t, got.ExecutionContext.ExecutionTerminal)
					require.Equal(t, 999999, got.Usage.TotalTokens)
					require.Equal(t, msg.IsCompleted, got.IsCompleted)
					return
				}
				terminal := got.ExecutionContext.ExecutionTerminal
				require.NotNil(t, terminal)
				require.Equal(t, "access_denied", terminal.Code)
				switch name {
				case "legacy":
					require.Equal(t, 999999, got.Usage.TotalTokens)
					require.Equal(t, 888888, terminal.Usage.TotalTokens)
				case "unknown-partial":
					require.Nil(t, got.Usage)
					require.Nil(t, terminal.Usage)
					require.True(t, got.ExecutionContext.UsagePartial)
				case "scale-only":
					require.Equal(t, 0.7, got.Usage.ContextTokenScale)
					require.Nil(t, terminal.Usage)
					require.True(t, got.ExecutionContext.UsagePartial)
				default:
					require.Equal(t, 148183, got.Usage.TotalTokens)
					require.Equal(t, 98048, got.Usage.CacheReadTokens)
					require.Equal(t, got.Usage, terminal.Usage)
					require.True(t, got.ExecutionContext.UsagePartial)
					require.True(t, terminal.UsagePartial)
					require.False(t, terminal.UsageComplete)
				}
				// Already-terminal same-request returns unchanged, even a new/invalid cut;
				// this remains first-write idempotence, never a history update or CAS.
				before, err := json.Marshal(got)
				require.NoError(t, err)
				replay := types.WithBoundFailureUsageCut(context.Background(),
					&types.AgentUsageSettlement{
						SessionID: "wrong",
						TurnID:    42,
					})
				require.NoError(t, repo.FinalizeMessageFailure(replay, msg.SessionID, msg.ID, msg.RequestID, payload))
				var after types.Message
				require.NoError(t, db.First(&after, "id = ?", msg.ID).Error)
				raw, err := json.Marshal(after)
				require.NoError(t, err)
				require.JSONEq(t, string(before), string(raw))
			})
		}
	})
}
