package repository

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

func (r *knowledgeRepository) SnapshotAssetTask(ctx context.Context, tenant uint64, kb string,
	ids, chunks []string,
) (types.AssetTaskContext, error) {
	return types.CaptureAssetTaskResources(ctx, r.db, tenant, kb, ids, chunks)
}

func (r *knowledgeRepository) AssetBatchTaskContext(ctx context.Context, tenant uint64, kb string,
	ids, chunks []string, proof types.AssetTaskContext,
) (context.Context, []string, []string, error) {
	return types.AdmitAssetTaskResources(ctx, r.db, tenant, kb, ids, chunks, proof)
}

func (r *knowledgeRepository) PendingAssetIndexDispatches(ctx context.Context,
	after int64,
) ([]types.TaskPendingOp, error) {
	var rows []types.TaskPendingOp
	err := r.db.WithContext(ctx).Where("task_type=? AND scope=? AND op=?",
		types.TypeIndexDelete, "asset_index_delete_v1", "pending").Where("id>?", after).
		Order("id").Limit(100).Find(&rows).Error
	return rows, err
}

// Keep the original intent and a durable diagnostic instead of occupying the
// pending recovery window forever. Neither state represents successful cleanup.
func (r *knowledgeRepository) DiagnoseAssetIndexDispatch(ctx context.Context, id int64) error {
	return r.db.WithContext(ctx).Model(&types.TaskPendingOp{}).
		Where("id=? AND task_type=? AND scope=? AND op=?", id,
			types.TypeIndexDelete, "asset_index_delete_v1", "pending").
		Updates(map[string]any{"op": "invalid", "fail_count": gorm.Expr("fail_count+1")}).Error
}

func (r *knowledgeRepository) TerminalAssetIndexDispatch(ctx context.Context, tenant uint64, key string) error {
	return r.db.WithContext(ctx).Model(&types.TaskPendingOp{}).
		Where("tenant_id=? AND task_type=? AND scope=? AND dedup_key=? AND op=?",
			tenant, types.TypeIndexDelete, "asset_index_delete_v1", key, "pending").
		Updates(map[string]any{"op": "terminal", "fail_count": gorm.Expr("fail_count+1")}).Error
}

func (r *knowledgeRepository) CompleteAssetIndexDispatch(ctx context.Context, tenant uint64, key string) error {
	return r.db.WithContext(ctx).Model(&types.TaskPendingOp{}).
		Where("tenant_id=? AND task_type=? AND scope=? AND dedup_key=? AND op=?",
			tenant, types.TypeIndexDelete, "asset_index_delete_v1", key, "pending").Update("op", "completed").Error
}

// CheckAssetDestructiveTask rejects pre-upgrade deletes for any retained asset,
// including a restored one. It never removes or rewrites queued task records.
func (r *knowledgeRepository) CheckAssetDestructiveTask(
	ctx context.Context, tenant uint64, kb string, ids []string,
) error {
	if !types.AssetLifecycleGuardsEnabled(r.db) {
		return nil
	}
	query := r.db.WithContext(ctx).Table("knowledge_asset_lifecycles AS a").
		Joins("JOIN knowledges k ON k.id=a.knowledge_id AND k.tenant_id=a.tenant_id").
		Where("a.tenant_id=?", tenant)
	if len(ids) > 0 {
		query = query.Where("a.knowledge_id IN ?", ids)
	} else {
		query = query.Where("k.knowledge_base_id=?", kb)
	}
	var count int64
	if err := query.Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return types.ErrAssetTaskSuperseded
	}
	return nil
}

// AssetTaskContext verifies the persisted lifecycle before any queued model work.
// Empty legacy versions are zero. Chunk-only deliveries resolve their owner by
// exact persisted identity rather than trusting an optional payload parent.
func (r *knowledgeRepository) AssetTaskContext(
	ctx context.Context, tenant uint64, id, chunk string, version int64,
) (context.Context, bool, error) {
	if !types.AssetLifecycleGuardsEnabled(r.db) {
		return ctx, false, nil
	}
	if chunk != "" {
		var parent struct{ KnowledgeID string }
		if err := r.db.WithContext(ctx).
			Raw("SELECT knowledge_id FROM chunks WHERE tenant_id=? AND id=?", tenant, chunk).
			Scan(&parent).Error; err != nil {
			return ctx, true, err
		}
		if parent.KnowledgeID == "" || (id != "" && id != parent.KnowledgeID) {
			return ctx, true, types.ErrAssetNotVisible
		}
		id = parent.KnowledgeID
	}
	if id == "" {
		return types.WithLegacyReadScope(ctx), true, nil
	}
	var owner uint64
	if err := r.db.WithContext(ctx).Raw("SELECT tenant_id FROM knowledges WHERE id=?", id).
		Scan(&owner).Error; err != nil {
		return ctx, true, err
	}
	if owner == 0 || owner != tenant {
		return ctx, true, types.ErrAssetNotVisible
	}
	ctx = types.WithAssetTaskFence(types.WithLegacyReadScope(ctx), id, version)
	err := types.CheckAssetDocumentRead(r.db.WithContext(ctx), id, "")
	return ctx, true, err
}
