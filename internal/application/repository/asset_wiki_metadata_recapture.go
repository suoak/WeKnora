package repository

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// Revisit ONLY completed identities in the existing asset repair ledger.
// This is called by normal repair housekeeping, never reads/boot/deployment.
// A candidate is not a grant: queueAssetWikiRepairPages independently selects
// current authorized inputs, checks navigation and parks unsupported results.
func recaptureWikiMetadataLineage(ctx context.Context, db *gorm.DB, now time.Time, limit int) error {
	if db.Name() != "postgres" || !types.AssetLifecycleGuardsEnabled(db) {
		return nil
	}
	var receipts []types.TaskPendingOp
	var failures []error
	if err := db.WithContext(ctx).Where("scope='wiki_asset_repair' AND task_type='wiki:ingest' AND op='repaired'").
		Where("claimed_at IS NULL OR claimed_at<=?", now.Add(-assetWikiRetryDelay)).Order("id").Limit(limit).
		Find(&receipts).Error; err != nil {
		return err
	}
	for _, receipt := range receipts {
		if err := ctx.Err(); err != nil {
			return err
		}
		var old WikiSinglePageRefreshTarget
		if json.Unmarshal(receipt.Payload, &old) != nil || old.PageID == "" {
			continue
		}
		err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			// Updating only this scheduling timestamp rotates a bounded ledger
			// window; retained payload/evidence and metadata attestations survive.
			claimed := tx.Model(&types.TaskPendingOp{}).Where("id=? AND scope='wiki_asset_repair' AND op='repaired' "+
				"AND (claimed_at IS NULL OR claimed_at<=?)", receipt.ID, now.Add(-assetWikiRetryDelay)).
				Update("claimed_at", now)
			if claimed.Error != nil {
				return claimed.Error
			}
			if claimed.RowsAffected != 1 {
				return nil
			}
			var page types.WikiPage
			if err := tx.Raw("SELECT * FROM wiki_pages WHERE id=? AND tenant_id=? AND knowledge_base_id=? "+
				"AND deleted_at IS NULL AND last_edit_source=? AND last_editor_id=''", old.PageID, receipt.TenantID,
				receipt.ScopeID, types.WikiEditSourcePipeline).Scan(&page).Error; err != nil {
				return err
			}
			if page.ID == "" || page.Version <= old.Version {
				return nil
			}
			affected, err := types.WikiAssetMetadataAffected(tx, &page)
			if err != nil || !affected {
				return err
			}
			if err := types.CheckWikiAssetMetadataAttestation(tx, &page); err == nil {
				return nil
			} else if !WikiLinkReadDenied(err) {
				return err
			}
			// An exact current-version repair identity, including a parked or
			// failed attempt, must never be reset/rearmed by this recapture.
			var existing int64
			key := wikiDigest([]any{page.ID, page.Version, page.BodyDependencyETag()})
			if err := tx.Model(&types.TaskPendingOp{}).Where("tenant_id=? AND scope='wiki_asset_repair' "+
				"AND scope_id=? AND dedup_key=?", page.TenantID, page.KnowledgeBaseID, key).Count(&existing).Error; err != nil {
				return err
			}
			if existing != 0 {
				return nil
			}
			err = queueAssetWikiRepairPages(ctx, tx, page.TenantID, page.KnowledgeBaseID, []*types.WikiPage{&page})
			if WikiLinkReadDenied(err) {
				return nil // This candidate stays denied; do not starve healthy lanes.
			}
			return err
		})
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
