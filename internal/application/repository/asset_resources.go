package repository

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/types"
)

// CheckAssetResourceDeletion is applied before the physical storage driver.
// Retention remains effective after a restore; P0 has no purge capability.
func (r *resourceRepository) CheckAssetResourceDeletion(ctx context.Context, reference string) error {
	if !types.AssetLifecycleGuardsEnabled(r.db) {
		return nil
	}
	var retained bool
	err := r.db.WithContext(ctx).Raw(`SELECT EXISTS(SELECT 1 FROM resources r
JOIN resource_bindings b ON b.resource_id=r.id AND b.owner_type='knowledge_asset'
WHERE r.id=? OR r.physical_path=? OR ('resource://' || r.handle)=?)`,
		reference, reference, reference).Scan(&retained).Error
	if err != nil {
		return err
	}
	if retained {
		return errors.New("knowledge asset bytes are retained; permanent deletion is disabled")
	}
	return nil
}

// CheckAssetResourceRead gates old grant tokens and historical physical URLs.
func (r *resourceRepository) CheckAssetResourceRead(ctx context.Context, reference string) error {
	_, err := (&tenantRepository{db: r.db}).checkAssetFileRead(ctx, 0, reference)
	return err
}

func (r *tenantRepository) checkAssetFileRead(ctx context.Context, tenant uint64, path string) (bool, error) {
	if !types.AssetLifecycleGuardsEnabled(r.db) {
		return false, nil
	}
	var bindings []struct {
		OwnerType   string
		KnowledgeID string
		KBID        string
		Active      bool
	}
	err := r.db.WithContext(ctx).Raw(`SELECT b.owner_type,
COALESCE(k.id,tr.knowledge_id) AS knowledge_id,COALESCE(k.knowledge_base_id,tr.knowledge_base_id) AS kb_id,
CASE WHEN COALESCE(k.id,tr.knowledge_id) IS NOT NULL AND NOT EXISTS(
 SELECT 1 FROM knowledge_asset_lifecycles a WHERE a.tenant_id=r.tenant_id
 AND a.knowledge_id=COALESCE(k.id,tr.knowledge_id) AND a.state<>'active')
 AND EXISTS(SELECT 1 FROM knowledges live WHERE live.id=COALESCE(k.id,tr.knowledge_id) AND live.deleted_at IS NULL)
 THEN TRUE ELSE FALSE END AS active
FROM resources r JOIN resource_bindings b ON b.resource_id=r.id
LEFT JOIN knowledges k ON b.owner_type='knowledge' AND k.id=b.owner_id AND k.tenant_id=r.tenant_id
LEFT JOIN knowledge_trash_records tr ON b.owner_type='knowledge_asset' AND tr.id=b.owner_id AND tr.tenant_id=r.tenant_id
WHERE (r.id=? OR r.physical_path=? OR ('resource://' || r.handle)=?) AND (?=0 OR r.tenant_id=?)
AND b.owner_type IN ('knowledge','knowledge_asset')`, path, path, path, tenant, tenant).Scan(&bindings).Error
	if err != nil {
		return true, err
	}
	for _, binding := range bindings {
		if !binding.Active {
			return true, types.ErrAssetNotVisible
		}
		if err := types.CheckLegacySourceRead(r.db.WithContext(ctx), binding.KnowledgeID, binding.KBID); err != nil {
			return true, err
		}
	}
	return len(bindings) > 0, nil
}

// CheckLegacyFileRead composes lifecycle and existing source/owner checks.
func (r *tenantRepository) CheckLegacyFileRead(ctx context.Context, tenant uint64, path string) (bool, error) {
	assetManaged, err := r.checkAssetFileRead(ctx, tenant, path)
	if err != nil {
		return assetManaged, err
	}
	legacyManaged, err := r.checkLegacySourceFileRead(ctx, tenant, path)
	return assetManaged || legacyManaged, err
}
