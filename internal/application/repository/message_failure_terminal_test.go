package repository

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// scopedFailureFinalizer is the narrow server-only failure terminal capability
// the scoped error-seal path needs. It is deliberately not part of the public
// MessageRepository surface: callers must bind the exact session/message/request
// and may persist only safe failure metadata, usage and counters.
type scopedFailureFinalizer interface {
	FinalizeMessageFailure(ctx context.Context, sessionID, messageID, requestID string, payload []byte) error
}

// TestScopedStreamFailureTerminalAfterErrorSeal reproduces the empty-answer
// chain: the scoped error path seals the row as completed and clears proof, so
// the ordinary completion defer is rejected and safe failure metadata plus
// usage are lost. A failed terminal must stay distinguishable from a successful
// answer and must remain closed to late producers.
func TestScopedStreamFailureTerminalAfterErrorSeal(t *testing.T) {
	userStatusBackends(t, func(t *testing.T, db *gorm.DB) {
		require.NoError(t, db.AutoMigrate(&types.Message{}, &types.MessageArtifactRecord{}))
		repo := NewMessageRepository(db).(*messageRepository)
		ctx := context.Background()
		const sessionID, requestID = "failure-session", "failure-request"
		message := &types.Message{
			SessionID: sessionID, RequestID: requestID, Role: "assistant",
			ExecutionContext: types.MessageExecutionContext{
				KnowledgeScope: &types.KnowledgeScope{
					Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
				},
			},
		}
		require.NoError(t, db.Create(message).Error)
		evidence := types.References{{
			KnowledgeID: "doc-source", KnowledgeBaseID: "kb-source",
			Metadata: map[string]string{
				"tenant_id": "2", "web_source_updated_at": "2026-12-15T01:00:00Z",
			},
		}}
		require.NoError(t, repo.UpdatePendingMessageEvidence(ctx, sessionID, message.ID, evidence))
		require.NoError(t, repo.ClearMessageEvidence(ctx, sessionID, message.ID))

		// The defer's ordinary success-style update must remain rejected after
		// the error seal; it must not reopen content, references or proof.
		late := &types.Message{
			ID: message.ID, SessionID: sessionID, RequestID: requestID, Role: "assistant",
			Content: "late source body", IsCompleted: true,
			KnowledgeReferences: evidence,
			ExecutionContext: types.MessageExecutionContext{
				KnowledgeScope: &types.KnowledgeScope{
					Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
				},
				KnowledgeEvidence: evidence, KnowledgeEvidenceVerified: true,
			},
		}
		require.ErrorIs(t, repo.UpdateMessage(ctx, late), access.ErrForbidden,
			"ordinary update must not reopen a sealed scoped row")
		// Existing behavior: the failed defer write leaves the unsafe answer
		// state with no safe terminal metadata and no billable usage.
		sealedBefore, err := repo.GetMessageStreamAuth(ctx, sessionID, message.ID)
		require.NoError(t, err)
		require.True(t, sealedBefore.IsCompleted)
		require.Empty(t, sealedBefore.Content)
		require.Nil(t, sealedBefore.Usage, "the error seal itself has no answer usage")
		beforeRaw, err := json.Marshal(sealedBefore.ExecutionContext)
		require.NoError(t, err)
		require.NotContains(t, string(beforeRaw), "execution_terminal",
			"the error seal alone cannot record a safe failure terminal")

		// Persisting the safe failure terminal must work on the sealed row.
		payload, err := json.Marshal(map[string]interface{}{
			"state":           "failed",
			"stage":           "agent_execution",
			"code":            "deadline_exceeded",
			"stop_reason":     "retrieval_deadline",
			"deadline_origin": "retrieval_child",
			"duration_ms":     189573,
			"total_steps":     7,
			"tool_calls":      11,
			"usage": map[string]interface{}{
				"prompt_tokens": 120, "completion_tokens": 30, "total_tokens": 150,
			},
			"usage_complete": true,
		})
		require.NoError(t, err)
		// The parent revision has only the ordinary defer path, which is
		// rejected by retainStreamProof. Keep that attempt so the comparison
		// exercises the existing chain before asserting the missing terminal.
		if finalizer, ok := interface{}(repo).(scopedFailureFinalizer); ok {
			require.NoError(t, finalizer.FinalizeMessageFailure(ctx, sessionID, message.ID, requestID, payload))
		} else {
			require.ErrorIs(t, repo.UpdateMessage(ctx, late), access.ErrForbidden)
		}
		projection, err := repo.GetMessageStreamAuth(ctx, sessionID, message.ID)
		require.NoError(t, err)
		require.True(t, projection.IsCompleted)
		require.Empty(t, projection.Content)
		require.Empty(t, projection.KnowledgeReferences)
		require.False(t, projection.ExecutionContext.KnowledgeEvidenceVerified)
		require.Nil(t, projection.ExecutionContext.KnowledgeEvidence)
		require.NotNil(t, projection.Usage, "failure usage must survive the error seal")
		require.Equal(t, 150, projection.Usage.TotalTokens)

		var stored types.Message
		require.NoError(t, db.Where("id = ?", message.ID).First(&stored).Error)
		raw, err := json.Marshal(stored.ExecutionContext)
		require.NoError(t, err)
		var execution map[string]interface{}
		require.NoError(t, json.Unmarshal(raw, &execution))
		terminal, ok := execution["execution_terminal"].(map[string]interface{})
		require.True(t, ok, "safe failure terminal metadata must persist: %s", string(raw))
		require.Equal(t, "failed", terminal["state"])
		require.Equal(t, "deadline_exceeded", terminal["code"])
		require.Equal(t, "retrieval_deadline", terminal["stop_reason"])
		require.EqualValues(t, 11, terminal["tool_calls"])
		require.EqualValues(t, 7, terminal["total_steps"])
		require.NotContains(t, string(raw), "late source body")

		// Duplicate error/defer finalization is idempotent for the same bound
		// session/message/request and must not double usage or reopen proof.
		finalizer, ok := interface{}(repo).(scopedFailureFinalizer)
		require.True(t, ok, "scoped failure terminal capability is missing")
		require.NoError(t, finalizer.FinalizeMessageFailure(ctx, sessionID, message.ID, requestID, payload))
		require.ErrorIs(t, finalizer.FinalizeMessageFailure(ctx, sessionID, message.ID, "other-request", payload),
			access.ErrForbidden)
		require.ErrorIs(t, repo.UpdatePendingMessageEvidence(ctx, sessionID, message.ID, evidence),
			access.ErrForbidden)
		after, err := repo.GetMessageStreamAuth(ctx, sessionID, message.ID)
		require.NoError(t, err)
		require.NotNil(t, after.Usage)
		require.Equal(t, 150, after.Usage.TotalTokens)
		require.False(t, after.ExecutionContext.KnowledgeEvidenceVerified)
	})
}

func TestWebScopedStreamFailureTerminalConcurrentFinalizeAndSeal(t *testing.T) {
	userStatusBackends(t, func(t *testing.T, db *gorm.DB) {
		require.NoError(t, db.AutoMigrate(&types.Message{}, &types.MessageArtifactRecord{}))
		repo := NewMessageRepository(db).(*messageRepository)
		ctx := context.Background()
		message := &types.Message{
			SessionID: "concurrent-failure-session", RequestID: "concurrent-request", Role: "assistant",
			Content: "must stay hidden", ExecutionContext: types.MessageExecutionContext{
				KnowledgeScope: &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces},
			},
		}
		require.NoError(t, db.Create(message).Error)
		evidence := types.References{{
			KnowledgeID: "doc-source", KnowledgeBaseID: "kb-source",
			Metadata: map[string]string{
				"tenant_id": "2", "web_source_updated_at": "2026-12-15T01:00:00Z",
			},
		}}
		require.NoError(t, repo.UpdatePendingMessageEvidence(ctx, message.SessionID, message.ID, evidence))
		require.NoError(t, repo.ClearMessageEvidence(ctx, message.SessionID, message.ID))
		payload, err := json.Marshal(map[string]interface{}{
			"state": "failed", "stage": "agent_execution", "code": "deadline_exceeded",
			"stop_reason": "retrieval_deadline", "deadline_origin": "retrieval_child",
			"usage": map[string]interface{}{
				"prompt_tokens": 120, "completion_tokens": 30, "total_tokens": 150,
			},
			"usage_complete": true,
		})
		require.NoError(t, err)

		if db.Name() == "postgres" {
			// Real row locks must serialize repeated finalizers on separate
			// connections; any request mismatch or partial overwrite is a failure.
			const workers = 8
			start := make(chan struct{})
			errs := make(chan error, workers)
			var wg sync.WaitGroup
			for i := 0; i < workers; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					errs <- repo.FinalizeMessageFailure(ctx, message.SessionID, message.ID, message.RequestID, payload)
				}()
			}
			close(start)
			wg.Wait()
			close(errs)
			for err := range errs {
				require.NoError(t, err)
			}
		} else {
			require.NoError(t, repo.FinalizeMessageFailure(
				ctx, message.SessionID, message.ID, message.RequestID, payload))
		}
		projection, err := repo.GetMessageStreamAuth(ctx, message.SessionID, message.ID)
		require.NoError(t, err)
		require.Equal(t, 150, projection.Usage.TotalTokens)
		require.NotNil(t, projection.ExecutionContext.ExecutionTerminal)
		require.Equal(t, "concurrent-request", projection.ExecutionContext.ExecutionTerminal.RequestID)
		require.False(t, projection.ExecutionContext.KnowledgeEvidenceVerified)
		require.ErrorIs(t, repo.FinalizeMessageFailure(
			ctx, message.SessionID, message.ID, "other-concurrent-request", payload), access.ErrForbidden)

		// A pending row must never be finalized by a racing finalizer before
		// its error seal commits, and the final sealed state must stay failed.
		pending := &types.Message{
			SessionID: "pending-failure-session", RequestID: "pending-request", Role: "assistant",
			ExecutionContext: types.MessageExecutionContext{
				KnowledgeScope: &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces},
			},
		}
		require.NoError(t, db.Create(pending).Error)
		require.NoError(t, repo.UpdatePendingMessageEvidence(ctx, pending.SessionID, pending.ID, evidence))
		require.ErrorIs(t, repo.FinalizeMessageFailure(
			ctx, pending.SessionID, pending.ID, pending.RequestID, payload), access.ErrForbidden,
			"pending scoped rows require the error seal before failure finalization")
		require.NoError(t, repo.ClearMessageEvidence(ctx, pending.SessionID, pending.ID))
		require.NoError(t, repo.FinalizeMessageFailure(
			ctx, pending.SessionID, pending.ID, pending.RequestID, payload))
		sealed, err := repo.GetMessageStreamAuth(ctx, pending.SessionID, pending.ID)
		require.NoError(t, err)
		require.True(t, sealed.IsCompleted)
		require.NotNil(t, sealed.ExecutionContext.ExecutionTerminal)
		require.Nil(t, sealed.ExecutionContext.KnowledgeEvidence)
	})
}
