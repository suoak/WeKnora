package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	apperrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestU1R1RealServicePreservesBoundCutAndAuthorization(t *testing.T) {
	failureTerminalBackends(t, func(t *testing.T, db *gorm.DB) {
		require.NoError(t, db.AutoMigrate(&types.Session{}, &types.Message{}, &types.MessageArtifactRecord{}))
		session := &types.Session{ID: "u1-owner", TenantID: 1, UserID: "alice"}
		require.NoError(t, db.Create(session).Error)
		msg := &types.Message{
			SessionID:   session.ID,
			RequestID:   "r",
			Role:        "assistant",
			IsCompleted: true,
			Usage: &types.TokenUsage{
				TotalTokens: 999999,
			},
		}
		require.NoError(t, db.Create(msg).Error)
		svc := &messageService{
			messageRepo: repository.NewMessageRepository(db),
			sessionRepo: repository.NewSessionRepository(db),
		}
		payload, err := json.Marshal(types.MessageExecutionTerminal{
			State: "failed",
			Code:  "access_denied",
			Stage: "agent_execution",
		})
		require.NoError(t, err)
		cut := &types.AgentUsageSettlement{
			SessionID: session.ID,
			MessageID: msg.ID,
			RequestID: "r",
			TurnID:    1,
			Usage: &types.TokenUsage{
				TotalTokens:     148183,
				CacheReadTokens: 98048,
			},
			Partial: true,
		}
		ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(1))
		ctx = context.WithValue(ctx, types.UserIDContextKey, "alice")
		ctx = types.WithBoundFailureUsageCut(ctx, cut)
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		bob := context.WithValue(ctx, types.UserIDContextKey, "bob")
		require.ErrorIs(t,
			svc.FinalizeMessageFailure(bob,
				session.ID,
				msg.ID,
				"r",
				payload),
			apperrors.ErrSessionNotFound)
		bad := types.CloneAgentUsageSettlement(cut)
		bad.RequestID = "other"
		require.ErrorIs(t,
			svc.FinalizeMessageFailure(types.WithBoundFailureUsageCut(ctx,
				bad),
				session.ID,
				msg.ID,
				"r",
				payload),
			access.ErrForbidden)
		var unchanged types.Message
		require.NoError(t, db.First(&unchanged, "id = ?", msg.ID).Error)
		require.Nil(t, unchanged.ExecutionContext.ExecutionTerminal)
		require.NoError(t, svc.FinalizeMessageFailure(ctx, session.ID, msg.ID, "r", payload))
		var got types.Message
		require.NoError(t, db.First(&got, "id = ?", msg.ID).Error)
		require.Equal(t, 148183, got.Usage.TotalTokens)
		require.Equal(t, 98048, got.Usage.CacheReadTokens)
		require.Equal(t, got.Usage, got.ExecutionContext.ExecutionTerminal.Usage)
		require.True(t, got.ExecutionContext.UsagePartial)
		require.Equal(t, "access_denied", got.ExecutionContext.ExecutionTerminal.Code)
	})
}
