package repository

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
)

// LifecycleSearchExclusions supplies engine-side predicates before any TopK.
// Scope authorization remains the caller's responsibility and is not widened.
func (r *knowledgeRepository) LifecycleSearchExclusions(ctx context.Context, kbIDs []string) ([]string, error) {
	if !types.AssetLifecycleGuardsEnabled(r.db) || len(kbIDs) == 0 {
		return nil, nil
	}
	var ids []string
	err := r.db.WithContext(ctx).Table("knowledge_asset_lifecycles AS a").
		Joins("JOIN knowledges k ON k.id=a.knowledge_id AND k.tenant_id=a.tenant_id").
		Where("k.knowledge_base_id IN ? AND a.state<>'active'", kbIDs).Pluck("a.knowledge_id", &ids).Error
	return ids, err
}

// IsAssetSourceSuppressed checks stable source identity independently of cursor.
func (r *DataSourceRepository) IsAssetSourceSuppressed(
	ctx context.Context, tenant uint64, source, external string,
) (bool, error) {
	if !types.AssetLifecycleGuardsEnabled(r.db) {
		return false, nil
	}
	var exists bool
	err := r.db.WithContext(ctx).Raw(`SELECT EXISTS(SELECT 1 FROM knowledge_sync_suppressions
WHERE tenant_id=? AND data_source_id=? AND external_id=? AND released_at IS NULL)`,
		tenant, source, external).Scan(&exists).Error
	return exists, err
}
