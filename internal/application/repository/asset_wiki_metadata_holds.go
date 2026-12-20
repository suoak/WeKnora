package repository

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// This marker rotates bounded housekeeping candidates only. It is neither a
// model task nor a freshness receipt and never admits any page/source read.
const wikiMetadataScanScope = "wiki_asset_metadata_scan"

func recaptureWikiMetadataHolds(ctx context.Context, db *gorm.DB, now time.Time, limit int) error {
	db = db.WithContext(ctx)
	affected, err := types.WikiAssetMetadataAffectedSQL(db, "p")
	if err != nil {
		return err
	}
	visible, err := types.WikiAssetMetadataReadPredicate(db, "p")
	if err != nil {
		return err
	}
	var candidates []struct {
		Tenant   uint64
		KB, ID   string
		Version  int
		Observed *time.Time
	}
	// Start from durable resolved hold identities, not an inventory of business
	// pages. Old repaired queue receipts are deliberately not prerequisites.
	query := db.WithContext(ctx).Table("knowledge_asset_wiki_holds h").
		Select("p.tenant_id AS tenant,p.knowledge_base_id AS kb,p.id,p.version,MAX(scan.claimed_at) AS observed").
		Joins("JOIN wiki_pages p ON p.tenant_id=h.tenant_id AND p.id=h.page_id").
		Joins("JOIN knowledge_bases kb ON kb.id=p.knowledge_base_id AND kb.tenant_id=p.tenant_id AND kb.deleted_at IS NULL").
		Joins("JOIN tenants t ON t.id=p.tenant_id AND t.status='active' AND t.deleted_at IS NULL").
		Joins("LEFT JOIN task_pending_ops scan ON scan.scope=? AND scan.tenant_id=p.tenant_id "+
			"AND scan.scope_id=p.knowledge_base_id AND scan.dedup_key=p.id || ':' || p.version::text", wikiMetadataScanScope).
		Where("h.resolved_at IS NOT NULL AND h.page_version<p.version AND p.deleted_at IS NULL "+
			"AND p.last_edit_source=? AND p.last_editor_id=''", types.WikiEditSourcePipeline).
		Where(affected).Where("NOT (?)", visible).
		Where(`NOT EXISTS(SELECT 1 FROM task_pending_ops attempted WHERE attempted.scope='wiki_asset_repair'
 AND attempted.tenant_id=p.tenant_id AND attempted.scope_id=p.knowledge_base_id
 AND attempted.payload->>'page_id'=p.id AND attempted.payload->>'version'=p.version::text)`).
		Group("p.id,p.tenant_id,p.knowledge_base_id,p.version").
		Having("MAX(scan.claimed_at) IS NULL OR MAX(scan.claimed_at)<=?", now.Add(-assetWikiRetryDelay)).
		Order("observed ASC NULLS FIRST,p.tenant_id,p.id").Limit(limit)
	if err := query.Scan(&candidates).Error; err != nil {
		return err
	}
	var failures []error
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			// A body-free scheduling observation confers no authority. Aggregate
			// MAX handles duplicate concurrent markers without a new schema/index.
			key := candidate.ID + ":" + strconv.Itoa(candidate.Version)
			updated := tx.Model(&types.TaskPendingOp{}).Where("tenant_id=? AND scope=? AND scope_id=? AND dedup_key=?",
				candidate.Tenant, wikiMetadataScanScope, candidate.KB, key).Update("claimed_at", now)
			if updated.Error != nil {
				return updated.Error
			}
			if updated.RowsAffected == 0 {
				if err := tx.Create(&types.TaskPendingOp{
					TenantID: candidate.Tenant, Scope: wikiMetadataScanScope,
					ScopeID: candidate.KB, DedupKey: key,
					TaskType: "wiki:metadata_scan", Op: "observed", Payload: []byte(`{}`),
					ClaimedAt: &now, EnqueuedAt: now,
				}).Error; err != nil {
					return err
				}
			}
			var page types.WikiPage
			if err := tx.Raw("SELECT * FROM wiki_pages WHERE id=? AND tenant_id=? AND knowledge_base_id=? "+
				"AND version=? AND deleted_at IS NULL AND last_edit_source=? AND last_editor_id=''", candidate.ID,
				candidate.Tenant, candidate.KB, candidate.Version, types.WikiEditSourcePipeline).Scan(&page).Error; err != nil {
				return err
			}
			if page.ID == "" {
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
			err = queueAssetWikiRepairPages(ctx, tx, page.TenantID, page.KnowledgeBaseID, []*types.WikiPage{&page})
			if WikiLinkReadDenied(err) {
				return nil
			}
			return err
		})
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
