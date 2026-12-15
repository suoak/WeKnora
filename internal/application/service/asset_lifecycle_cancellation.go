package service

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/journal"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const assetCancellationTask = "asset:lifecycle"

// drainAssetTaskCancellations confirms the persisted admission fence only.
// It never mutates queues or claims queue absence or Wiki repair completion.
// Legacy cancellation intents are consumed without deleting historical jobs.
func drainAssetTaskCancellations(ctx context.Context, db *gorm.DB,
	inspector interfaces.TaskInspector, records []string,
) error {
	if db == nil || !types.AssetLifecycleGuardsEnabled(db) {
		return ErrInvalidAssetRequest
	}
	query := db.WithContext(ctx).Where("task_type=? AND scope=? AND op IN ?",
		assetCancellationTask, "knowledge_asset", []string{"trash", "cancel_tasks", "verify_task_fence"}).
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
			mark := recordAssetTaskFenceFailure(ctx, db, op.ID)
			failures = append(failures, errors.Join(err, mark))
		}
	}
	return errors.Join(failures...)
}

func recordAssetTaskFenceFailure(ctx context.Context, db *gorm.DB, id int64) error {
	failureCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	return db.WithContext(failureCtx).Model(&types.TaskPendingOp{}).
		Where("id=? AND op IN ?", id, []string{"trash", "cancel_tasks", "verify_task_fence"}).
		Updates(map[string]any{"fail_count": gorm.Expr("fail_count+1"), "claimed_at": time.Now().UTC()}).Error
}

func confirmAssetTaskCancellation(ctx context.Context, db *gorm.DB,
	inspector interfaces.TaskInspector, id int64,
) error {
	// No external IO runs while the transaction owns database locks.
	work, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return db.WithContext(work).Transaction(func(tx *gorm.DB) error {
		var op types.TaskPendingOp
		err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Where("id=? AND task_type=? AND scope=? AND op IN ?", id,
				assetCancellationTask, "knowledge_asset",
				[]string{"trash", "cancel_tasks", "verify_task_fence"}).Take(&op).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var target AssetOperationResult
		if json.Unmarshal(op.Payload, &target) != nil || target.KnowledgeID == "" ||
			target.KnowledgeID != op.ScopeID || target.RecordID == "" || target.RecordID != op.DedupKey ||
			(target.State != assetlifecycle.Trashed && target.State != assetlifecycle.Archived &&
				target.State != assetlifecycle.Revoked) || target.Version < 1 || op.TenantID == 0 {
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
		if life.Version < target.Version || !types.AssetLifecycleGuardsEnabled(tx) {
			return ErrInvalidAssetRequest
		}
		if life.State == target.State && life.Version == target.Version {
			if record.RestoredAt != nil {
				return ErrInvalidAssetRequest
			}
			outcome = "task_fence_confirmed"
		} else if life.Version == target.Version {
			return ErrInvalidAssetRequest
		}
		// Bind the repository to this transaction: using the parent pool here
		// deadlocks SQLite with MaxOpenConns=1 and weakens snapshot consistency.
		guard := repository.NewKnowledgeRepository(tx).(interface {
			AssetTaskContext(context.Context, uint64, string, string, int64) (context.Context, bool, error)
		})
		_, installed, fenceErr := guard.AssetTaskContext(work, op.TenantID, target.KnowledgeID, "", target.Version-1)
		if !installed || (!errors.Is(fenceErr, types.ErrAssetNotVisible) &&
			!errors.Is(fenceErr, types.ErrAssetTaskSuperseded)) {
			return errors.Join(ErrInvalidAssetRequest, fenceErr)
		}
		return tx.Model(&op).Update("op", outcome).Error
	})
}
