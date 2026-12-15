package service

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/journal"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const assetCancellationTask = "asset:lifecycle"

var errAssetCancellationPending = errors.New("asset task cancellation is not yet confirmed")

// drainAssetTaskCancellations consumes only the durable cancellation intent.
// Wiki contribution holds and other lifecycle work retain their own evidence;
// marking tasks_cancelled does not declare that those repairs are finished.
// Completed/superseded rows are retained, including their original payload.
func drainAssetTaskCancellations(ctx context.Context, db *gorm.DB,
	inspector interfaces.TaskInspector, records []string,
) error {
	if db == nil || inspector == nil || !types.AssetLifecycleGuardsEnabled(db) {
		return nil
	}
	query := db.WithContext(ctx).Where("task_type=? AND scope=? AND op IN ?",
		assetCancellationTask, "knowledge_asset", []string{"trash", "cancel_tasks"}).
		Where("claimed_at IS NULL OR claimed_at<=?", time.Now().UTC().Add(-time.Minute))
	if len(records) > 0 {
		query = query.Where("dedup_key IN ?", records)
	}
	var pending []types.TaskPendingOp
	if err := query.Order("fail_count,id").Limit(32).Find(&pending).Error; err != nil {
		return err
	}
	var failures []error
	for _, op := range pending {
		if ctx.Err() != nil {
			return errors.Join(append(failures, ctx.Err())...)
		}
		if err := confirmAssetTaskCancellation(ctx, db, inspector, op.ID); err != nil {
			// Failure rolls the claim back, then records a bounded retry delay.
			// No queue or historical payload is cleared to obtain a green result.
			mark := db.WithContext(ctx).Model(&types.TaskPendingOp{}).
				Where("id=? AND op IN ?", op.ID, []string{"trash", "cancel_tasks"}).
				Updates(map[string]any{"fail_count": gorm.Expr("fail_count+1"), "claimed_at": time.Now().UTC()}).Error
			failures = append(failures, errors.Join(err, mark))
		}
	}
	return errors.Join(failures...)
}

func confirmAssetTaskCancellation(ctx context.Context, db *gorm.DB,
	inspector interfaces.TaskInspector, id int64,
) error {
	// Restore uses the same KB lock. The database fence must outlive queue IO,
	// including an inspector that does not honor the supplied deadline. An HTTP
	// cancellation must not roll back the lock while that inspector still runs.
	// This is admitted server-owned compensation, not a detached document read.
	owner := context.WithoutCancel(ctx)
	work, cancel := context.WithTimeout(owner, 5*time.Second)
	defer cancel()
	return db.WithContext(owner).Transaction(func(tx *gorm.DB) error {
		var op types.TaskPendingOp
		err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Where("id=? AND task_type=? AND scope=? AND op IN ?", id,
				assetCancellationTask, "knowledge_asset", []string{"trash", "cancel_tasks"}).Take(&op).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var target AssetOperationResult
		if json.Unmarshal(op.Payload, &target) != nil || target.KnowledgeID == "" ||
			target.KnowledgeID != op.ScopeID || target.RecordID == "" || target.RecordID != op.DedupKey ||
			target.State != assetlifecycle.Trashed || target.Version < 1 || op.TenantID == 0 {
			return ErrInvalidAssetRequest
		}
		// This write also obtains SQLite's write fence before reading lifecycle
		// state (FOR UPDATE is deliberately ignored by that dialect).
		if err := tx.Model(&op).Update("claimed_at", time.Now().UTC()).Error; err != nil {
			return err
		}
		var record recycle.TrashRecord
		if err := tx.Select("id,tenant_id,knowledge_id,knowledge_base_id,restored_at").
			Where("id=? AND tenant_id=? AND knowledge_id=?", target.RecordID,
				op.TenantID, target.KnowledgeID).Take(&record).Error; err != nil {
			return err
		}
		lock := ""
		if tx.Name() == "postgres" {
			lock = " FOR UPDATE"
		}
		// Only persisted internal intent supplies these IDs. Raw reads avoid
		// applying ordinary body visibility to an intentionally trashed identity.
		var kb struct{ ID string }
		if err := tx.Raw("SELECT id FROM knowledge_bases WHERE id=? AND tenant_id=?"+lock,
			record.KnowledgeBaseID, op.TenantID).Scan(&kb).Error; err != nil {
			return err
		}
		if kb.ID == "" {
			return ErrInvalidAssetRequest
		}
		var document struct{ KnowledgeBaseID string }
		if err := tx.Raw("SELECT knowledge_base_id FROM knowledges WHERE id=? AND tenant_id=?",
			target.KnowledgeID, op.TenantID).Scan(&document).Error; err != nil {
			return err
		}
		if document.KnowledgeBaseID != record.KnowledgeBaseID {
			return ErrInvalidAssetRequest
		}
		var life journal.Record
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("tenant_id=? AND knowledge_id=?", op.TenantID, target.KnowledgeID).Take(&life).Error; err != nil {
			return err
		}
		outcome := "tasks_superseded"
		if life.State == assetlifecycle.Trashed && life.Version == target.Version {
			if record.RestoredAt != nil {
				return ErrInvalidAssetRequest
			}
			if _, _, err := inspector.CancelTasksForKnowledge(work, target.KnowledgeID); err != nil {
				return err
			}
			// Some backends return best-effort counts while logging cancellation
			// failures. Confirm absence instead of treating those counts as proof.
			queued, err := inspector.HasQueuedTasksForKnowledge(work, target.KnowledgeID)
			if err != nil {
				return err
			}
			if queued {
				return errAssetCancellationPending
			}
			outcome = "tasks_cancelled"
		}
		return tx.Model(&op).Update("op", outcome).Error
	})
}
