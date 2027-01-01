package repository

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const streamAuthColumns = "id, session_id, request_id, role, is_completed, agent_tenant_id, " +
	"knowledge_references, execution_context, usage"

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
	if stored.IsCompleted && stored.ExecutionContext.ExecutionTerminal != nil {
		return nil, access.ErrForbidden // A stopped successor cannot be revived by an unscoped late save either.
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

// FinalizeMessageFailure persists safe terminal failure metadata and trusted
// usage/counters on an already-sealed scoped row without reopening its scope,
// content, references or source proof. The write is bound to the exact
// session/message/request identity and is idempotent: an existing terminal for
// the same request is returned unchanged, while a different request is refused.
// An explicitly pending HTTP Stop may receive its first bound usage Cut later;
// that narrow write never changes the existing failure cause or proof seal.
func (r *messageRepository) FinalizeMessageFailure(
	ctx context.Context, session, id, requestID string, payload []byte,
) error {
	var terminal types.MessageExecutionTerminal
	if err := json.Unmarshal(payload, &terminal); err != nil {
		return access.ErrForbidden
	}
	normalized := types.NormalizeMessageExecutionTerminal(&terminal)
	if normalized == nil || normalized.State != types.MessageExecutionTerminalStateFailed {
		return access.ErrForbidden
	}
	if requestID == "" {
		return access.ErrForbidden
	}
	normalized.RequestID = requestID
	var stop struct {
		UsagePending bool `json:"usage_pending"`
	}
	if err := json.Unmarshal(payload, &stop); err != nil {
		return access.ErrForbidden
	}
	if stop.UsagePending && (normalized.Code != "cancelled" || normalized.StopReason != "parent_cancelled") {
		return access.ErrForbidden
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		message, err := loadStreamAuth(tx, session, id, true)
		if err != nil {
			return err
		}
		if message.Role != "assistant" || message.SessionID != session || message.ID != id ||
			message.RequestID != requestID {
			return access.ErrForbidden
		}
		scoped := message.ExecutionContext.KnowledgeScope != nil
		if existing := message.ExecutionContext.ExecutionTerminal; existing != nil {
			if existing.RequestID == requestID && existing.State == types.MessageExecutionTerminalStateFailed {
				// Load the private receipt under the same row lock. It is kept
				// in existing JSON metadata, not a new column or public DTO.
				var raw []byte
				if err := tx.Model(&types.Message{}).Select("execution_context").
					Where("session_id = ? AND id = ?", session, id).Row().Scan(&raw); err != nil {
					return err
				}
				var receipt failureUsageReceipt
				if err := json.Unmarshal(raw, &receipt); err != nil {
					return err
				}
				cut, present := types.BoundFailureUsageCut(ctx)
				if !receipt.Pending || receipt.Settled || !present {
					return nil // Existing first-write idempotence, including late cuts.
				}
				if !cut.Matches(session, id, requestID) || !message.IsCompleted ||
					message.ExecutionContext.KnowledgeEvidenceVerified || existing.Code != "cancelled" ||
					existing.StopReason != "parent_cancelled" {
					return access.ErrForbidden
				}
				execution := message.ExecutionContext
				execution.ExecutionTerminal = types.CloneMessageExecutionTerminal(existing)
				applyFailureUsageCut(&execution, cut)
				return writeFailureUsage(tx, message, execution, types.CloneUsage(cut.Usage),
					failureUsageReceipt{Settled: true})
			}
			return access.ErrForbidden
		}
		// A verified proof belongs to a successful answer; a failure terminal
		// must never overwrite or clear it.
		if message.ExecutionContext.KnowledgeEvidenceVerified {
			return access.ErrForbidden
		}
		if scoped && !message.IsCompleted {
			// Scoped rows are finalized only after the error/stop seal.
			return access.ErrForbidden
		}
		execution := message.ExecutionContext
		execution.ExecutionTerminal = normalized
		receipt := failureUsageReceipt{}
		usage := types.NormalizeTerminalUsage(message.Usage)
		if usage == nil {
			usage = types.NormalizeTerminalUsage(normalized.Usage)
		}
		// This is the first terminal write. An existing pending Stop is handled
		// above; the cut never bypasses row/proof/seal checks.
		if cut, present := types.BoundFailureUsageCut(ctx); present {
			if !cut.Matches(message.SessionID, message.ID, message.RequestID) {
				return access.ErrForbidden
			}
			applyFailureUsageCut(&execution, cut)
			receipt.Settled = true
			// Preserve a trusted calibration-only value on the message, while
			// terminal/analytics still require real reported token counters.
			usage = types.CloneUsage(cut.Usage)
		} else if stop.UsagePending {
			receipt.Pending = true
			normalized.Usage, normalized.UsageComplete, normalized.UsagePartial = nil, false, true
			execution.UsagePartial = true
		}
		return writeFailureUsage(tx, message, execution, usage, receipt)
	})
}

type failureUsageReceipt struct {
	Pending bool `json:"failure_usage_pending,omitempty"`
	Settled bool `json:"failure_usage_settled,omitempty"`
}

func applyFailureUsageCut(execution *types.MessageExecutionContext, cut *types.AgentUsageSettlement) {
	terminal := execution.ExecutionTerminal
	terminal.Usage = types.NormalizeTerminalUsage(cut.Usage)
	terminal.UsagePartial = cut.Partial
	terminal.UsageComplete = terminal.Usage != nil && !cut.Partial
	execution.UsagePartial = cut.Partial
}

func writeFailureUsage(tx *gorm.DB, message *types.Message, execution types.MessageExecutionContext,
	usage *types.TokenUsage, receipt failureUsageReceipt,
) error {
	metadata := struct {
		types.MessageExecutionContext
		failureUsageReceipt
	}{execution, receipt}
	raw, err := json.Marshal(metadata)
	if err != nil {
		return err
	}
	query := tx.Model(&types.Message{}).
		Where("session_id = ? AND id = ? AND request_id = ?", message.SessionID, message.ID, message.RequestID)
	if message.ExecutionContext.KnowledgeScope != nil {
		query = query.Where("is_completed = ?", true)
	}
	return query.Updates(map[string]any{
		"execution_context": string(raw), "usage": usage, "is_completed": true, "updated_at": time.Now(),
	}).Error
}
