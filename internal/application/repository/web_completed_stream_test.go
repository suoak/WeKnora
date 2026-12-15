package repository

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestWebCompletedStreamEvidenceSurvivesLateClear(t *testing.T) {
	userStatusBackends(t, func(t *testing.T, db *gorm.DB) {
		require.NoError(t, db.AutoMigrate(&types.Message{}))
		r := NewMessageRepository(db).(*messageRepository)
		ctx := context.Background()
		evidence := types.References{{KnowledgeID: "source", KnowledgeBaseID: "kb", Metadata: map[string]string{
			"tenant_id": "2", "web_source_updated_at": "2026-12-15T01:00:00Z",
		}}}
		message := &types.Message{
			SessionID: "completed-stream", Role: "assistant", IsCompleted: true,
			ExecutionContext: types.MessageExecutionContext{
				KnowledgeScope:    &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces},
				KnowledgeEvidence: evidence, KnowledgeEvidenceVerified: true,
			},
		}
		require.NoError(t, db.Create(message).Error)
		require.NoError(t, r.ClearMessageEvidence(ctx, message.SessionID, message.ID))
		stored, err := r.GetMessageStreamAuth(ctx, message.SessionID, message.ID)
		require.NoError(t, err)
		require.True(t, stored.IsCompleted)
		require.True(t, stored.ExecutionContext.KnowledgeEvidenceVerified)
		require.Equal(t, evidence, stored.ExecutionContext.KnowledgeEvidence)
		require.ErrorIs(t, r.UpdatePendingMessageEvidence(ctx, message.SessionID, message.ID, evidence),
			access.ErrForbidden)
	})
}
