package repository

import (
	"context"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// DeleteAssetResource serializes registered object deletion against retention.
// It commits a tombstone before physical I/O so a crash cannot leave an active
// catalog identity for bytes that may already be gone. Retries use that same
// tombstone and never require an active resource lookup.
func (r *resourceRepository) DeleteAssetResource(
	ctx context.Context,
	reference string,
	remove func(context.Context, string) error,
) (bool, error) {
	if !types.AssetLifecycleGuardsEnabled(r.db) {
		return false, nil
	}
	var resources []types.StoredResource
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Unscoped().Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id=? OR physical_path=? OR ('resource://' || handle)=?", reference, reference, reference).
			Order("id").Find(&resources).Error; err != nil {
			return err
		}
		for _, resource := range resources {
			var holds int64
			if err := tx.Table("resource_bindings").
				Where("resource_id=? AND owner_type='knowledge_asset'", resource.ID).Count(&holds).Error; err != nil {
				return err
			}
			if holds != 0 {
				return errors.New("knowledge asset bytes are retained; permanent deletion is disabled")
			}
		}
		for _, resource := range resources {
			changes := map[string]any{"state": types.ResourceStateDeleted, "deleted_at": time.Now().UTC()}
			if err := tx.Unscoped().Model(&types.StoredResource{}).Where("id=?", resource.ID).
				Updates(changes).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return true, err
	}
	seen := map[string]bool{}
	for _, resource := range resources {
		if !seen[resource.PhysicalPath] {
			if err := remove(ctx, resource.PhysicalPath); err != nil {
				return true, err
			}
			seen[resource.PhysicalPath] = true
		}
	}
	return len(resources) > 0, nil
}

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
 AND EXISTS(SELECT 1 FROM resource_bindings current_binding WHERE current_binding.resource_id=r.id
 AND current_binding.owner_type='knowledge' AND current_binding.owner_id=COALESCE(k.id,tr.knowledge_id)
 AND current_binding.tenant_id=r.tenant_id)
 THEN TRUE ELSE FALSE END AS active
FROM resources r JOIN resource_bindings b ON b.resource_id=r.id
LEFT JOIN knowledges k ON k.tenant_id=r.tenant_id AND
((b.owner_type='knowledge' AND k.id=b.owner_id) OR
 (b.owner_type='knowledge_asset' AND b.owner_id=('active:' || k.id)))
LEFT JOIN knowledge_trash_records tr ON b.owner_type='knowledge_asset' AND tr.id=b.owner_id AND tr.tenant_id=r.tenant_id
WHERE (r.id=? OR r.physical_path=? OR ('resource://' || r.handle)=?) AND (?=0 OR r.tenant_id=?)
AND b.owner_type IN ('knowledge','knowledge_asset')`, path, path, path, tenant, tenant).Scan(&bindings).Error
	if err != nil {
		return true, err
	}
	for _, binding := range bindings {
		if !binding.Active {
			continue
		}
		if err := types.CheckLegacySourceRead(r.db.WithContext(ctx), binding.KnowledgeID, binding.KBID); err != nil {
			continue
		}
		return true, nil
	}
	if len(bindings) > 0 {
		return true, types.ErrAssetNotVisible
	}
	return false, nil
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

// CheckAnonymousFileRead rejects legacy HMAC links for catalogued or original
// knowledge bytes. Those signatures contain no issuer/owner/version evidence;
// current authorization must instead be replayed by the /r capability route.
// Unregistered legacy renderings retain their existing signed-link behavior.
func (r *tenantRepository) CheckAnonymousFileRead(ctx context.Context, tenant uint64, path string) error {
	if !types.AssetLifecycleGuardsEnabled(r.db) {
		return nil
	}
	if tenant == 0 || path == "" {
		return types.ErrAssetNotVisible
	}
	providerPath := path
	if _, inner, scoped := types.ParseStorageBackendPath(path); scoped {
		providerPath = inner
	}
	var protected bool
	err := r.db.WithContext(ctx).Raw(`SELECT
EXISTS(SELECT 1 FROM resources r WHERE r.tenant_id=? AND
 (r.id=? OR ('resource://' || r.handle)=? OR r.physical_path IN (?,?) OR
 r.physical_path=('storage://' || r.storage_backend_id || '/' || ?))) OR
EXISTS(SELECT 1 FROM knowledges k WHERE k.tenant_id=? AND k.file_path IN (?,?))`,
		tenant, path, path, path, providerPath, providerPath, tenant, path, providerPath).Scan(&protected).Error
	if err != nil {
		return err
	}
	if protected {
		return types.ErrAssetNotVisible
	}
	return nil
}
