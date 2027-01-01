package repository

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestU1StopSealAcceptsOnlyFirstBoundUsageCut(t *testing.T) {
	userStatusBackends(t, func(t *testing.T, db *gorm.DB) {
		require.NoError(t, db.AutoMigrate(&types.Message{}, &types.MessageArtifactRecord{}))
		repo := NewMessageRepository(db).(*messageRepository)
		for _, order := range []string{"stop_before_cut", "cut_before_stop"} {
			t.Run(order, func(t *testing.T) {
				ctx := context.Background()
				msg := &types.Message{
					SessionID: "s-" + order, RequestID: "B", Role: "assistant",
					ExecutionContext: types.MessageExecutionContext{
						KnowledgeScope: &types.KnowledgeScope{
							Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
						},
					},
				}
				require.NoError(t, db.Create(msg).Error)
				require.NoError(t, repo.ClearMessageEvidence(ctx, msg.SessionID, msg.ID))
				stop := []byte(`{"state":"failed","code":"cancelled",` +
					`"stage":"agent_execution","stop_reason":"parent_cancelled",` +
					`"usage_pending":true}`)
				cut := &types.AgentUsageSettlement{
					SessionID: msg.SessionID, MessageID: msg.ID, RequestID: "B", TurnID: 1,
					Usage: &types.TokenUsage{TotalTokens: 7, CacheReadTokens: 3}, Partial: true,
				}
				cutCtx := types.WithBoundFailureUsageCut(ctx, cut)
				if order == "stop_before_cut" {
					require.NoError(t, repo.FinalizeMessageFailure(ctx, msg.SessionID, msg.ID, "B", stop))
					wrong := types.CloneAgentUsageSettlement(cut)
					wrong.RequestID = "A"
					require.ErrorIs(t,
						repo.FinalizeMessageFailure(types.WithBoundFailureUsageCut(ctx,
							wrong),
							msg.SessionID,
							msg.ID,
							"B",
							stop),
						access.ErrForbidden)
				}
				require.NoError(t, repo.FinalizeMessageFailure(cutCtx, msg.SessionID, msg.ID, "B", stop))
				require.NoError(t, repo.FinalizeMessageFailure(ctx, msg.SessionID, msg.ID, "B", stop))
				var stored types.Message
				require.NoError(t, db.First(&stored, "id = ?", msg.ID).Error)
				require.Equal(t, cut.Usage, stored.Usage)
				require.True(t, stored.IsCompleted)
				require.True(t, stored.ExecutionContext.UsagePartial)
				require.False(t, stored.ExecutionContext.ExecutionTerminal.UsageComplete)
				require.Equal(t, "cancelled", stored.ExecutionContext.ExecutionTerminal.Code)
				before, err := json.Marshal(stored)
				require.NoError(t, err)
				late := types.CloneAgentUsageSettlement(cut)
				late.TurnID++
				late.Usage.TotalTokens = 999
				require.NoError(t,
					repo.FinalizeMessageFailure(types.WithBoundFailureUsageCut(ctx,
						late),
						msg.SessionID,
						msg.ID,
						"B",
						stop))
				var after types.Message
				require.NoError(t, db.First(&after, "id = ?", msg.ID).Error)
				raw, err := json.Marshal(after)
				require.NoError(t, err)
				require.JSONEq(t, string(before), string(raw), "late cuts cannot replace the durable first cut")
				require.ErrorIs(t,
					repo.UpdatePendingMessageEvidence(ctx,
						msg.SessionID,
						msg.ID,
						types.References{}),
					access.ErrForbidden)
				require.Empty(t, after.Content)
				require.Empty(t, after.KnowledgeReferences)
				require.False(t, after.ExecutionContext.KnowledgeEvidenceVerified)
				lateBody := after
				lateBody.Content = "must not revive the stopped successor"
				require.ErrorIs(t, repo.UpdateMessage(ctx, &lateBody), access.ErrForbidden)
			})
		}
		// A pending Stop can also seal an unscoped successor. Unknown Cut
		// settles once without inventing counters or opening a late writer.
		msg := &types.Message{SessionID: "unscoped", RequestID: "B", Role: "assistant"}
		require.NoError(t, db.Create(msg).Error)
		stop := []byte(`{"state":"failed","code":"cancelled","stop_reason":"parent_cancelled","usage_pending":true}`)
		require.NoError(t, repo.FinalizeMessageFailure(context.Background(), msg.SessionID, msg.ID, "B", stop))
		cut := &types.AgentUsageSettlement{
			SessionID: msg.SessionID,
			MessageID: msg.ID,
			RequestID: "B",
			TurnID:    2,
			Partial:   true,
		}
		require.NoError(t,
			repo.FinalizeMessageFailure(types.WithBoundFailureUsageCut(context.Background(),
				cut),
				msg.SessionID,
				msg.ID,
				"B",
				stop))
		var unknown types.Message
		require.NoError(t, db.First(&unknown, "id = ?", msg.ID).Error)
		require.Nil(t, unknown.Usage)
		require.True(t, unknown.ExecutionContext.UsagePartial)
		require.Nil(t, unknown.ExecutionContext.ExecutionTerminal.Usage)
		require.False(t, unknown.ExecutionContext.ExecutionTerminal.UsageComplete)
		unknown.Content = "late unscoped body"
		require.ErrorIs(t, repo.UpdateMessage(context.Background(), &unknown), access.ErrForbidden)
	})
}
