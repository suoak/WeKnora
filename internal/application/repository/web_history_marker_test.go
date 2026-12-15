package repository

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestWebKnowledgeHistoryMarkerDetectsLegacyReplayBoundary(t *testing.T) {
	userStatusBackends(t, func(t *testing.T, db *gorm.DB) {
		require.NoError(t, db.AutoMigrate(&types.Session{}, &types.Message{}, &types.MessageArtifactRecord{}))
		repository := NewMessageRepository(db).(*messageRepository)
		ctx := context.Background()
		session := &types.Session{TenantID: 1, UserID: "web_user:controlled"}
		require.NoError(t, db.Create(session).Error)
		message := &types.Message{SessionID: session.ID, Role: "assistant", Content: "not needed for marker discovery"}
		require.NoError(t, db.Create(message).Error)
		scoped, err := repository.HasScopedKnowledgeHistory(ctx, session.ID)
		require.NoError(t, err)
		require.False(t, scoped)
		matches, err := repository.SearchMessagesByKeyword(ctx, session.TenantID, session.UserID, "marker", nil, 10)
		require.NoError(t, err)
		require.Len(t, matches, 1)
		require.NoError(t, db.Model(message).Update("execution_context",
			`{"knowledge_scope":{"mode":"selected","tenant_ids":[2]}}`).Error)
		scoped, err = repository.HasScopedKnowledgeHistory(ctx, session.ID)
		require.NoError(t, err)
		require.True(t, scoped, "later omitted-scope callers must still detect scoped historical answers")
		matches, err = repository.SearchMessagesByKeyword(ctx, session.TenantID, session.UserID, "marker", nil, 10)
		require.NoError(t, err)
		require.Empty(t, matches, "legacy keyword retrieval must exclude scoped bodies before content matching")
		other, err := repository.HasScopedKnowledgeHistory(ctx, "another-session")
		require.NoError(t, err)
		require.False(t, other)
		require.NoError(t, db.Delete(message).Error)
		scoped, err = repository.HasScopedKnowledgeHistory(ctx, session.ID)
		require.NoError(t, err)
		require.False(t, scoped)
	})
}
