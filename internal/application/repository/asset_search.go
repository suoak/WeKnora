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
	allowed, err := types.AssetSourceReadPredicate(r.db.WithContext(ctx), "k")
	if err != nil {
		return nil, err
	}
	// Metadata-only exclusion inventory intentionally includes inactive rows.
	// Normal read callbacks would remove those rows and defeat pre-TopK scope.
	err = r.db.WithContext(ctx).Raw(`SELECT k.id FROM knowledges k
LEFT JOIN knowledge_asset_lifecycles a ON a.knowledge_id=k.id AND a.tenant_id=k.tenant_id
WHERE k.knowledge_base_id IN ? AND (k.deleted_at IS NOT NULL OR a.state<>'active' OR NOT (`+
		allowed.SQL+`))`, kbIDs).Scan(&ids).Error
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
