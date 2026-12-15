package repository

import (
	"context"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const streamAuthColumns = "id, session_id, request_id, role, is_completed, agent_tenant_id, " +
	"knowledge_references, execution_context"

func loadStreamAuth(tx *gorm.DB, session, id string, lock bool) (*types.Message, error) {
	query := tx.Select(streamAuthColumns).Where("session_id = ? AND id = ?", session, id)
	if lock {
		query = query.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	var message types.Message
	if err := query.First(&message).Error; err != nil {
		return nil, err
	}
	return &message, nil
}

// GetMessageStreamAuth reads only stream authorization metadata, never a body or artifacts.
func (r *messageRepository) GetMessageStreamAuth(ctx context.Context, session, id string) (*types.Message, error) {
	return loadStreamAuth(r.db.WithContext(ctx), session, id, false)
}

// UpdatePendingMessageEvidence atomically extends a pending server evidence closure.
func (r *messageRepository) UpdatePendingMessageEvidence(ctx context.Context, session, id string,
	evidence types.References,
) error {
	if evidence == nil {
		return access.ErrForbidden
	}
	clean, err := types.CanonicalKnowledgeEvidence(evidence)
	if err != nil {
		return access.ErrForbidden
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		message, err := loadStreamAuth(tx, session, id, true)
		if err != nil {
			return err
		}
		if message.Role != "assistant" || message.IsCompleted || message.ExecutionContext.KnowledgeScope == nil {
			return access.ErrForbidden
		}
		execution := message.ExecutionContext
		if execution.KnowledgeEvidenceVerified && !types.KnowledgeEvidenceExtends(execution.KnowledgeEvidence, clean) {
			return access.ErrForbidden
		}
		execution.KnowledgeEvidence, execution.KnowledgeEvidenceVerified = clean, true
		return tx.Model(&types.Message{}).Where("session_id = ? AND id = ? AND is_completed = ?", session, id, false).
			Updates(map[string]any{"execution_context": execution, "updated_at": time.Now()}).Error
	})
}

// ClearMessageEvidence seals an interrupted scoped stream against late proof writers.
func (r *messageRepository) ClearMessageEvidence(ctx context.Context, session, id string) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		message, err := loadStreamAuth(tx, session, id, true)
		if err != nil {
			return err
		}
		if message.ExecutionContext.KnowledgeScope == nil || message.Role != "assistant" {
			return access.ErrForbidden
		}
		if message.IsCompleted {
			// A delayed producer failure must not erase valid final evidence.
			// Completed reads still resolve current permissions independently.
			return nil
		}
		execution := message.ExecutionContext
		execution.KnowledgeEvidence, execution.KnowledgeEvidenceVerified = nil, false
		return tx.Model(&types.Message{}).Where("session_id = ? AND id = ?", session, id).
			Updates(map[string]any{
				"execution_context": execution, "is_completed": true, "updated_at": time.Now(),
			}).Error
	})
}

// retainStreamProof prevents ordinary partial saves from clobbering shared proof.
// It runs under the same row lock used by stream proof writers and interruption.
func retainStreamProof(tx *gorm.DB, message *types.Message) (*types.Message, error) {
	stored, err := loadStreamAuth(tx, message.SessionID, message.ID, true)
	if err != nil {
		return nil, err
	}
	if stored.ExecutionContext.KnowledgeScope == nil {
		return message, nil
	}
	if stored.IsCompleted {
		return nil, access.ErrForbidden
	}
	result := *message
	result.ExecutionContext.KnowledgeScope = stored.ExecutionContext.KnowledgeScope.Clone()
	if !message.IsCompleted {
		result.ExecutionContext.KnowledgeEvidence = stored.ExecutionContext.KnowledgeEvidence
		result.ExecutionContext.KnowledgeEvidenceVerified = stored.ExecutionContext.KnowledgeEvidenceVerified
	} else if message.ExecutionContext.KnowledgeEvidenceVerified {
		if message.ExecutionContext.KnowledgeEvidence == nil {
			return nil, access.ErrForbidden
		}
		clean, err := types.CanonicalKnowledgeEvidence(message.ExecutionContext.KnowledgeEvidence)
		if err != nil || (stored.ExecutionContext.KnowledgeEvidenceVerified &&
			!types.KnowledgeEvidenceExtends(stored.ExecutionContext.KnowledgeEvidence, clean)) {
			return nil, access.ErrForbidden
		}
		result.ExecutionContext.KnowledgeEvidence = clean
	} else {
		result.ExecutionContext.KnowledgeEvidence = nil
	}
	return &result, nil
}
