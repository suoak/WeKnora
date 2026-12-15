package repository

import (
	"context"
	"sync"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestWebPendingStreamEvidenceAtomicBoundary(t *testing.T) {
	userStatusBackends(t, func(t *testing.T, db *gorm.DB) {
		require.NoError(t, db.AutoMigrate(&types.Message{}, &types.MessageArtifactRecord{}))
		r := NewMessageRepository(db).(*messageRepository)
		ctx := context.Background()
		message := &types.Message{
			SessionID: "stream-session", Role: "assistant", Content: "secret body",
			ExecutionContext: types.MessageExecutionContext{KnowledgeScope: &types.KnowledgeScope{
				Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
			}},
		}
		require.NoError(t, db.Create(message).Error)
		message.IsCompleted = true
		message.ExecutionContext.KnowledgeEvidenceVerified = true
		require.ErrorIs(t, r.UpdateMessage(ctx, message), access.ErrForbidden,
			"a verified flag without an explicit provider snapshot is not proof")
		message.IsCompleted = false
		message.ExecutionContext.KnowledgeEvidenceVerified = false
		binding := func(id string) *types.SearchResult {
			return &types.SearchResult{
				KnowledgeID: id, KnowledgeBaseID: "kb", Content: "source body",
				Metadata: map[string]string{"tenant_id": "2", "web_source_updated_at": "2026-12-15T01:00:00Z"},
			}
		}
		a, b := binding("a"), binding("b")
		require.ErrorIs(t, r.UpdatePendingMessageEvidence(ctx, message.SessionID, message.ID, nil), access.ErrForbidden)
		require.NoError(t, r.UpdatePendingMessageEvidence(ctx, message.SessionID, message.ID, types.References{}))
		require.NoError(t, r.UpdatePendingMessageEvidence(ctx, message.SessionID, message.ID, types.References{a}))
		projection, err := r.GetMessageStreamAuth(ctx, message.SessionID, message.ID)
		require.NoError(t, err)
		require.Empty(t, projection.Content)
		require.Empty(t, projection.ExecutionContext.KnowledgeEvidence[0].Content)
		// A stale ordinary partial save cannot erase a newly persisted closure.
		require.NoError(t, r.UpdateMessage(ctx, message))
		projection, err = r.GetMessageStreamAuth(ctx, message.SessionID, message.ID)
		require.NoError(t, err)
		require.True(t, projection.ExecutionContext.KnowledgeEvidenceVerified)
		require.Len(t, projection.ExecutionContext.KnowledgeEvidence, 1)
		require.ErrorIs(t, r.UpdatePendingMessageEvidence(ctx, message.SessionID, message.ID, types.References{}),
			access.ErrForbidden)
		changed := binding("a")
		changed.Metadata["web_source_updated_at"] = "2026-12-15T02:00:00Z"
		require.ErrorIs(t, r.UpdatePendingMessageEvidence(ctx, message.SessionID, message.ID,
			types.References{changed}), access.ErrForbidden)
		require.NoError(t, r.UpdatePendingMessageEvidence(ctx, message.SessionID, message.ID, types.References{a, b}))
		message.IsCompleted = true
		message.ExecutionContext.KnowledgeEvidenceVerified = true
		message.ExecutionContext.KnowledgeEvidence = types.References{a}
		require.ErrorIs(t, r.UpdateMessage(ctx, message), access.ErrForbidden, "completion cannot shrink shared proof")
		require.NoError(t, r.ClearMessageEvidence(ctx, message.SessionID, message.ID))
		require.ErrorIs(t, r.UpdatePendingMessageEvidence(ctx, message.SessionID, message.ID, types.References{a, b}),
			access.ErrForbidden)
		require.ErrorIs(t, r.UpdateMessage(ctx, message), access.ErrForbidden,
			"a late producer cannot resurrect a sealed turn")
		projection, err = r.GetMessageStreamAuth(ctx, message.SessionID, message.ID)
		require.NoError(t, err)
		require.True(t, projection.IsCompleted)
		require.False(t, projection.ExecutionContext.KnowledgeEvidenceVerified)
		require.Empty(t, projection.ExecutionContext.KnowledgeEvidence)
		if db.Name() == "postgres" {
			// Real row locks must serialize clearing against producers in other
			// connections, not merely calls protected by one process mutex.
			concurrent := &types.Message{
				SessionID: "parallel-stream", Role: "assistant",
				ExecutionContext: types.MessageExecutionContext{
					KnowledgeScope: message.ExecutionContext.KnowledgeScope.Clone(),
				},
			}
			require.NoError(t, db.Create(concurrent).Error)
			start := make(chan struct{})
			failures := make(chan error, 12)
			var workers sync.WaitGroup
			for range 12 {
				workers.Go(func() {
					<-start
					failures <- r.UpdatePendingMessageEvidence(ctx, concurrent.SessionID, concurrent.ID,
						types.References{a})
				})
			}
			close(start)
			require.NoError(t, r.ClearMessageEvidence(ctx, concurrent.SessionID, concurrent.ID))
			workers.Wait()
			close(failures)
			for err := range failures {
				if err != nil {
					require.ErrorIs(t, err, access.ErrForbidden)
				}
			}
			sealed, err := r.GetMessageStreamAuth(ctx, concurrent.SessionID, concurrent.ID)
			require.NoError(t, err)
			require.True(t, sealed.IsCompleted)
			require.False(t, sealed.ExecutionContext.KnowledgeEvidenceVerified)
			require.Empty(t, sealed.ExecutionContext.KnowledgeEvidence)
		}
	})
}
