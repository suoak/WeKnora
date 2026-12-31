package repository

import (
	"context"
	"encoding/json"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// This dedicated row type has no hooks. Only this transaction uses it, after explicitly running
// the unchanged Message.BeforeCreate processing and restoring the bound ID.
type pendingMessageRow types.Message

func pendingPairMatches(key interfaces.PendingInputKey, user, assistant *types.Message) bool {
	if !key.Valid() || user == nil || assistant == nil {
		return false
	}
	u, a, request := key.IDs()
	return user.ID == u && assistant.ID == a && user.RequestID == request && assistant.RequestID == request &&
		user.SessionID == key.SessionID && assistant.SessionID == key.SessionID &&
		user.Role == "user" && assistant.Role == "assistant"
}

// PersistPendingInputPair is a narrowly scoped idempotent transaction. It does
// not overwrite existing rows, change the global hook, or grant model startup.
func (r *messageRepository) PersistPendingInputPair(ctx context.Context, key interfaces.PendingInputKey,
	user, assistant *types.Message,
) (*types.Message, *types.Message, error) {
	if !pendingPairMatches(key, user, assistant) || !user.IsCompleted || assistant.IsCompleted ||
		assistant.Content != "" || len(assistant.KnowledgeReferences) != 0 ||
		assistant.ExecutionContext.KnowledgeEvidenceVerified || len(assistant.ExecutionContext.KnowledgeEvidence) != 0 {
		return nil, nil, access.ErrForbidden
	}
	var savedUser, savedAssistant *types.Message
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var session types.Session
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND tenant_id = ? AND user_id = ?", key.SessionID, key.TenantID, key.OwnerID).
			First(&session).Error; err != nil {
			return err
		}
		var source types.Message
		if err := tx.Where("id = ? AND session_id = ? AND request_id = ? AND role = ?",
			key.SourceMessage, key.SessionID, key.SourceRun, "assistant").First(&source).Error; err != nil {
			return err
		}
		var rows []*types.Message
		if err := tx.Where("id IN ?", []string{user.ID, assistant.ID}).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			for _, input := range []*types.Message{user, assistant} {
				detached := *input
				if err := detached.BeforeCreate(tx); err != nil {
					return err
				}
				detached.ID = input.ID
				if err := tx.Table("messages").Create((*pendingMessageRow)(&detached)).Error; err != nil {
					return err
				}
				if err := insertMessageArtifacts(tx, []*types.Message{&detached}); err != nil {
					return err
				}
			}
			if err := tx.Where("id IN ?", []string{user.ID, assistant.ID}).Find(&rows).Error; err != nil {
				return err
			}
		}
		// Verify actual persisted IDs and the whole immutable user input. A
		// partial pair or conflicting existing primary key is never repaired.
		for _, row := range rows {
			if row.ID == user.ID {
				savedUser = row
			} else if row.ID == assistant.ID {
				savedAssistant = row
			}
		}
		if len(rows) != 2 || !pendingPairMatches(key, savedUser, savedAssistant) ||
			savedUser.Content != user.Content || savedUser.Channel != user.Channel ||
			savedAssistant.ModelID != assistant.ModelID || savedAssistant.AgentID != assistant.AgentID ||
			savedAssistant.AgentTenantID != assistant.AgentTenantID || savedAssistant.Channel != assistant.Channel {
			return access.ErrForbidden
		}
		gotContext, err := json.Marshal(savedAssistant.ExecutionContext)
		if err != nil {
			return err
		}
		wantContext, err := json.Marshal(assistant.ExecutionContext)
		if err != nil || string(gotContext) != string(wantContext) {
			return access.ErrForbidden
		}
		got, err := json.Marshal(savedUser.MentionedItems)
		if err != nil {
			return err
		}
		want, err := json.Marshal(user.MentionedItems)
		if err != nil {
			return err
		}
		// BeforeCreate normalizes a nil mention slice to the empty slice.
		if len(user.MentionedItems) > 0 && string(got) != string(want) ||
			len(user.MentionedItems) == 0 && len(savedUser.MentionedItems) != 0 {
			return access.ErrForbidden
		}
		return nil
	})
	if err != nil {
		return nil, nil, err // Includes uncertain transaction acknowledgement: no automatic claim/start.
	}
	return savedUser, savedAssistant, nil
}
