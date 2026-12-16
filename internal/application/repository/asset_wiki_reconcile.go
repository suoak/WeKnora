package repository

import (
	"context"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// ReconcileRestoredAssetWiki verifies the complete current source proof before
// releasing a retained page. It never returns retained text, rewrites a seal,
// or accepts a client assertion that an old page is valid. Changed contributions
// remain held for targeted regeneration rather than being recertified here.
func ReconcileRestoredAssetWiki(ctx context.Context, tx *gorm.DB, tenant uint64, kb, knowledge string) error {
	if !types.AssetLifecycleGuardsEnabled(tx) {
		return nil
	}
	var ids []string
	if err := tx.WithContext(ctx).Raw(`SELECT DISTINCT h.page_id FROM knowledge_asset_wiki_holds h
JOIN wiki_pages p ON p.id=h.page_id AND p.tenant_id=h.tenant_id
WHERE h.tenant_id=? AND p.knowledge_base_id=? AND h.knowledge_id=?
ORDER BY h.page_id`, tenant, kb, knowledge).Scan(&ids).Error; err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	proof, err := wikiDependencies(tx.WithContext(ctx), kb)
	proofUnavailable := false
	if errors.Is(err, ErrWikiMCPUnverified) || errors.Is(err, types.ErrLegacySourceRestricted) {
		// Queue identities grant no body access. Keep a reduced current page
		// readable while its original contributor awaits fresh full authority.
		proofUnavailable = true
		proof = &wikiGenerationProof{Tenant: tenant, KB: kb}
		err = nil
	}
	if err != nil {
		return err
	}
	for _, id := range ids {
		query := `SELECT * FROM wiki_pages WHERE id=? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL`
		if tx.Name() == "postgres" {
			query += " FOR UPDATE"
		}
		var page types.WikiPage
		// Private retained-row inspection, only for proof verification. Ordinary
		// repository readers continue to exclude every unresolved hold.
		if err := tx.WithContext(ctx).Raw(query, id, tenant, kb).Scan(&page).Error; err != nil {
			return err
		}
		if page.ID == "" {
			continue
		}
		var unresolved int64
		if err := tx.Raw(`SELECT COUNT(*) FROM knowledge_asset_wiki_holds h
LEFT JOIN knowledge_trash_records r ON r.id=h.trash_record_id AND r.tenant_id=h.tenant_id
LEFT JOIN knowledge_asset_lifecycles a ON a.tenant_id=h.tenant_id AND a.knowledge_id=h.knowledge_id
WHERE h.tenant_id=? AND h.page_id=? AND h.resolved_at IS NULL
AND (h.page_version<>? OR r.restored_at IS NULL OR a.state IS NULL OR a.state<>'active')`,
			tenant, id, page.Version).Scan(&unresolved).Error; err != nil {
			return err
		}
		var seal WikiMCPProvenance
		err := tx.Where("page_id=? AND tenant_id=? AND knowledge_base_id=?", id, tenant, kb).Take(&seal).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if page.PageType == types.WikiPageTypeIndex &&
				page.LastEditSource == types.WikiEditSourcePipeline &&
				page.LastEditorID == "" {
				if err := enqueueAssetWikiRepair(tx, &page, knowledge); err != nil {
					return err
				}
			}
			continue
		}
		if err != nil {
			return err
		}
		if isWikiManualSeal(&seal) {
			continue // Manual pages require their separate complete recovery proof.
		}
		if unresolved != 0 {
			if err := verifyWikiSeal(&page, proof, &seal, nil, false); err != nil {
				continue
			}
			if err := enqueueAssetWikiRepair(tx, &page, knowledge); err != nil {
				return err
			}
			continue
		}
		// A reduced-source replacement has its own valid body, but restoring
		// an omitted original contributor requires another fresh generation.
		present := false
		for _, ref := range page.SourceRefs {
			if types.WikiSourceKnowledgeID(ref) == knowledge {
				present = true
			}
		}
		if !present {
			if err := verifyWikiSeal(&page, proof, &seal, nil, false); err != nil {
				continue
			}
			if err := enqueueAssetWikiRepair(tx, &page, knowledge); err != nil {
				return err
			}
			continue
		}
		if proofUnavailable {
			if err := enqueueAssetWikiRepair(tx, &page, knowledge); err != nil {
				return err
			}
			continue
		}
		// Verify complete CURRENT source authority/integrity before deciding
		// whether to release the hold. The serving verifier intentionally
		// rejects this still-held row and cannot perform lifecycle admission.
		if err := verifyWikiSourceProof(tx.WithContext(ctx), &page, proof, false, nil); err != nil {
			if errors.Is(err, ErrWikiMCPUnverified) {
				// Reuse the source-driven derived reducer. The exact retained page
				// is durable evidence; the old body remains held until replacement.
				if IsWikiSourceVersionChanged(err) {
					if err := enqueueAssetWikiRepair(tx, &page, knowledge); err != nil {
						return err
					}
				}
				continue
			}
			return err
		}
		if err := tx.Table("knowledge_asset_wiki_holds").
			Where("tenant_id=? AND page_id=? AND resolved_at IS NULL", tenant, id).
			Update("resolved_at", time.Now().UTC()).Error; err != nil {
			return err
		}
		if err := retireAssetWikiRepairReceipt(tx, &page, "reconciled"); err != nil {
			return err
		}
	}
	return nil
}
