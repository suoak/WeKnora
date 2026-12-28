package repository

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func reparseJournalPresent(tx *gorm.DB) (bool, error) {
	var present bool
	switch tx.Name() {
	case "postgres":
		err := tx.Raw("SELECT to_regclass('knowledge_reparse_cleanups') IS NOT NULL").Scan(&present).Error
		return present, err
	case "sqlite":
		var count int64
		err := tx.Raw("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='knowledge_reparse_cleanups'").
			Scan(&count).Error
		return count == 1, err
	default:
		return false, types.ErrReparseCleanupReview
	}
}

func lockReparseGroup(tx *gorm.DB, kb string) error {
	if tx.Name() != "postgres" {
		return nil
	}
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,0))", "reparse:"+kb).Error
}

func rejectReparseHeldWrite(tx *gorm.DB, tenant uint64, kb, kid string, attempts ...int) error {
	present, err := reparseJournalPresent(tx)
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	var runs []types.KnowledgeReparseCleanup
	if err := tx.Where("tenant_id=? AND knowledge_base_id=? AND knowledge_id=?", tenant, kb, kid).
		Find(&runs).Error; err != nil {
		return err
	}
	if len(runs) == 0 {
		return nil
	}
	if len(runs) != 1 || len(attempts) != 1 {
		return types.ErrReparseCleanupReview
	}
	run := runs[0]
	id, version, fenced := types.AssetTaskFence(tx.Statement.Context)
	if run.State != "accounted" || run.DispatchState != "received" || run.ExecutionState == "review" ||
		attempts[0] != run.TargetAttempt || !fenced || id != kid || version != run.LifecycleVersion {
		return types.ErrReparseCleanupReview
	}
	return nil
}

// All new normal producer paths call this before locking original rows. It
// intentionally does not manufacture authority for a late alias or old task.
func guardReparsePendingInsert(tx *gorm.DB, ops []*types.TaskPendingOp) error {
	if len(ops) == 0 {
		return nil
	}
	present, err := reparseJournalPresent(tx)
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	// Existing guarded batches are one KB; the generic single insert is one row.
	for _, op := range ops {
		if op.TaskType != types.TypeWikiIngest || op.Scope != types.TaskScopeKnowledgeBase {
			continue
		}
		if err := lockReparseGroup(tx, op.ScopeID); err != nil {
			return err
		}
		var payload struct {
			KnowledgeID string `json:"knowledge_id"`
			Attempt     int    `json:"attempt"`
		}
		if err := json.Unmarshal(op.Payload, &payload); err != nil {
			return err
		}
		kid := op.DedupKey
		if kid == "" || (payload.KnowledgeID != "" && payload.KnowledgeID != kid) {
			return types.ErrReparseCleanupReview
		}
		if err := rejectReparseHeldWrite(tx, op.TenantID, op.ScopeID, kid, payload.Attempt); err != nil {
			return err
		}
	}
	return nil
}

// CreateRootAttempt retains the conservative single-flight contract for
// direct callers replaying a root request after an uncertain commit.
func (r *knowledgeSpanRepository) CreateRootAttempt(
	ctx context.Context,
	row *types.KnowledgeProcessingSpan,
) (int, error) {
	return r.createRootAttempt(ctx, row, false)
}

// CreateOrdinaryRootAttempt starts a distinct delivery, which can supersede
// interrupted work. A cleanup receipt still owns its document exclusively.
func (r *knowledgeSpanRepository) CreateOrdinaryRootAttempt(
	ctx context.Context,
	row *types.KnowledgeProcessingSpan,
) (int, error) {
	return r.createRootAttempt(ctx, row, true)
}

func (r *knowledgeSpanRepository) createRootAttempt(
	ctx context.Context,
	row *types.KnowledgeProcessingSpan,
	supersede bool,
) (int, error) {
	if row == nil || row.KnowledgeID == "" || row.SpanID == "" || row.Kind != types.SpanKindRoot ||
		row.ParentSpanID != "" {
		return 0, types.ErrReparseCleanupReview
	}
	var attempt int
	var inserted bool
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		present, err := reparseJournalPresent(tx)
		if err != nil {
			return err
		}
		if present {
			var identity struct {
				ID, KnowledgeBaseID string
				TenantID            uint64
			}
			if err := tx.Table("knowledges").Select("id,knowledge_base_id,tenant_id").
				Where("id=? AND deleted_at IS NULL", row.KnowledgeID).Take(&identity).Error; err != nil {
				return err
			}
			if err := lockReparseGroup(tx, identity.KnowledgeBaseID); err != nil {
				return err
			}
			var live types.Knowledge
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("id=? AND tenant_id=? AND knowledge_base_id=?", identity.ID, identity.TenantID,
					identity.KnowledgeBaseID).Take(&live).Error; err != nil {
				return err
			}
			if err := rejectReparseHeldWrite(tx, live.TenantID, live.KnowledgeBaseID, live.ID); err != nil {
				return err
			}
		} else if tx.Name() == "postgres" {
			if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,0))", "reparse-span:"+
				row.KnowledgeID).Error; err != nil {
				return err
			}
		}
		var same []types.KnowledgeProcessingSpan
		if err := tx.Where("knowledge_id=? AND span_id=? AND kind=?", row.KnowledgeID, row.SpanID, types.SpanKindRoot).
			Find(&same).Error; err != nil {
			return err
		}
		if len(same) > 0 {
			if len(same) != 1 || !sameReparseRootRequest(row, &same[0]) {
				return types.ErrReparseCleanupReview
			}
			attempt = same[0].Attempt
			return nil
		}
		if err := tx.Model(&types.KnowledgeProcessingSpan{}).
			Where("knowledge_id=?", row.KnowledgeID).Select("COALESCE(MAX(attempt),0)").Row().
			Scan(&attempt); err != nil {
			return err
		}
		if !supersede && attempt > 0 {
			var live int64
			if err := tx.Model(&types.KnowledgeProcessingSpan{}).
				Where("knowledge_id=? AND attempt=? AND status IN ?", row.KnowledgeID, attempt,
					[]string{types.SpanStatusPending, types.SpanStatusRunning}).Count(&live).Error; err != nil {
				return err
			}
			if live != 0 {
				return types.ErrReparseCleanupReview
			}
		}
		attempt++
		row.Attempt = attempt
		err = tx.Create(row).Error
		inserted = err == nil
		return err
	})
	if err != nil {
		if !inserted {
			return 0, fmt.Errorf("create processing root: %w", err)
		}
		// The generated SpanID is retained throughout this call. Read back only
		// that exact root after a possible COMMIT acknowledgement loss; never
		// infer absence from a failed read and allocate another root.
		var committed []types.KnowledgeProcessingSpan
		readErr := r.db.WithContext(ctx).
			Where("knowledge_id=? AND span_id=? AND kind=?", row.KnowledgeID, row.SpanID, types.SpanKindRoot).
			Find(&committed).Error
		if readErr == nil && len(committed) == 1 && sameReparseRootRequest(row, &committed[0]) {
			return committed[0].Attempt, nil
		}
		return 0, fmt.Errorf("create processing root: %w", err)
	}
	return attempt, nil
}

func sameReparseRootRequest(request, saved *types.KnowledgeProcessingSpan) bool {
	if request == nil || saved == nil || saved.Attempt <= 0 || request.KnowledgeID != saved.KnowledgeID ||
		request.SpanID != saved.SpanID || saved.Kind != types.SpanKindRoot || saved.ParentSpanID != "" ||
		request.Name != saved.Name || (request.Attempt > 0 && request.Attempt != saved.Attempt) {
		return false
	}
	left, err := json.Marshal(request.Metadata)
	if err != nil {
		return false
	}
	right, err := json.Marshal(saved.Metadata)
	return err == nil && bytes.Equal(left, right)
}
