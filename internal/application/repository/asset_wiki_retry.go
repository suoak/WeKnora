package repository

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	assetWikiRetryDelay       = 10 * time.Minute
	assetWikiMaxOrphanRetries = 3
)

// WikiAssetRepairWake contains only durable identities, never content or grants.
type WikiAssetRepairWake struct {
	TenantID         uint64
	KBID             string
	ReceiptID        int64
	Retry            int
	Ingest, Finalize bool
}

// ClaimWikiAssetRepairWakes throttles pending repair receipts and recaptures
// completed asset lineage only when its fresh metadata proof is missing.
// Healthy completed receipts never wake uploads. Orphan admission is bounded, captures
// fresh current authority, and never deletes/resets source work or dead letters.
func ClaimWikiAssetRepairWakes(
	ctx context.Context, db *gorm.DB, now time.Time, limit int,
) ([]WikiAssetRepairWake, error) {
	if limit < 1 || limit > 100 {
		return nil, ErrWikiMCPUnverified
	}
	recaptureErr := recaptureWikiMetadataLineage(ctx, db, now, limit)
	cutoff := now.Add(-assetWikiRetryDelay)
	var ids []int64
	err := db.WithContext(ctx).Table("task_pending_ops p").Select("p.id").
		Joins("JOIN knowledge_bases kb ON kb.id=p.scope_id AND kb.tenant_id=p.tenant_id AND kb.deleted_at IS NULL").
		Joins("JOIN tenants t ON t.id=p.tenant_id AND t.status='active' AND t.deleted_at IS NULL").
		Where("p.scope='wiki_asset_repair' AND p.task_type='wiki:ingest' AND p.op='repair'").
		Where("p.claimed_at IS NULL OR p.claimed_at<=?", cutoff).
		Where("p.fail_count<? OR EXISTS(SELECT 1 FROM task_pending_ops live WHERE live.tenant_id=p.tenant_id "+
			"AND live.scope_id=p.scope_id AND live.scope='knowledge_base' AND live.task_type='wiki:ingest')",
			assetWikiMaxOrphanRetries).Order("p.id").Limit(limit).Pluck("p.id", &ids).Error
	if err != nil {
		return nil, errors.Join(recaptureErr, err)
	}
	var wakes []WikiAssetRepairWake
	var failures []error
	if recaptureErr != nil {
		failures = append(failures, recaptureErr)
	}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return wakes, errors.Join(append(failures, err)...)
		}
		var wake *WikiAssetRepairWake
		err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var receipt types.TaskPendingOp
			err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where(
				"id=? AND scope='wiki_asset_repair' AND op='repair' AND (claimed_at IS NULL OR claimed_at<=?)",
				id, cutoff).Take(&receipt).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			count := func(taskType string) (int64, error) {
				var n int64
				err := tx.Table("task_pending_ops").Where(
					"tenant_id=? AND scope='knowledge_base' AND scope_id=? AND task_type=?",
					receipt.TenantID, receipt.ScopeID, taskType).Count(&n).Error
				return n, err
			}
			live, err := count("wiki:ingest")
			if err != nil {
				return err
			}
			retry := receipt.FailCount
			if live == 0 {
				if receipt.EnqueuedAt.After(cutoff) || receipt.FailCount >= assetWikiMaxOrphanRetries {
					return nil
				}
				var target WikiSinglePageRefreshTarget
				if json.Unmarshal(receipt.Payload, &target) != nil || target.PageID == "" {
					return ErrWikiMCPUnverified
				}
				var page types.WikiPage
				if err := tx.Raw("SELECT * FROM wiki_pages WHERE id=? AND tenant_id=? AND "+
					"knowledge_base_id=? AND deleted_at IS NULL", target.PageID, receipt.TenantID,
					receipt.ScopeID).Scan(&page).Error; err != nil {
					return err
				}
				if page.ID == "" || page.Version != target.Version || page.BodyDependencyETag() != target.BodyETag {
					return tx.Model(&receipt).Update("op", "superseded").Error
				}
				if err := queueAssetWikiRepairPages(ctx, tx, receipt.TenantID, receipt.ScopeID,
					[]*types.WikiPage{&page}); err != nil {
					return err
				}
				retry = receipt.FailCount + 1
				if err := tx.Model(&receipt).Update("fail_count", retry).Error; err != nil {
					return err
				}
				live, err = count("wiki:ingest")
				if err != nil {
					return err
				}
			}
			if err := tx.Model(&receipt).Update("claimed_at", now).Error; err != nil {
				return err
			}
			finalize, err := count("wiki:finalize")
			if err != nil {
				return err
			}
			if live > 0 || finalize > 0 {
				wake = &WikiAssetRepairWake{
					receipt.TenantID, receipt.ScopeID, receipt.ID,
					retry, live > 0, finalize > 0,
				}
			}
			return nil
		})
		if err != nil {
			failures = append(failures, err)
		} else if wake != nil {
			wakes = append(wakes, *wake)
		}
	}
	return wakes, errors.Join(failures...)
}
