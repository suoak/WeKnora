package repository

import (
	"context"
	"slices"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// UpdateBacklink changes only the derived incoming-link set under a row lock.
// It never writes a caller's stale body, status, sources or other metadata.
func (r *wikiPageRepository) UpdateBacklink(ctx context.Context, kb, target, source string, add bool) error {
	return withWikiMCPProofWrite(ctx, func() error {
		// Write-internal reads must not append old/new versions to a caller's
		// shared response observation ledger. This changes no caller authority.
		writeCtx := types.WithWikiMetadataWriteRead(types.WithLegacyReadScope(ctx))
		return r.db.WithContext(writeCtx).Transaction(func(tx *gorm.DB) error {
			var bookkeeping *wikiMetadataBookkeeping
			if types.AssetLifecycleGuardsEnabled(tx) && tx.Name() == "postgres" {
				tenant, _ := types.TenantIDFromContext(ctx)
				if proof, ok := ctx.Value(wikiGenerationProofKey{}).(*wikiGenerationProof); ok {
					if tenant != 0 && tenant != proof.Tenant {
						return ErrWikiMCPUnverified
					}
					tenant = proof.Tenant
				}
				if tenant == 0 {
					tenant = types.CallerFromContext(ctx).TenantID
				}
				if tenant == 0 {
					return types.ErrLegacySourceRestricted
				}
				// Untrusted lock discovery only. The normal caller-bound read
				// below and exact current receipt validation remain mandatory.
				var proposed types.WikiPage
				if err := tx.Raw("SELECT * FROM wiki_pages WHERE tenant_id=? AND knowledge_base_id=? "+
					"AND slug=? AND deleted_at IS NULL", tenant, kb, target).Scan(&proposed).Error; err != nil {
					return err
				}
				if proposed.ID == "" {
					return ErrWikiPageNotFound
				}
				if add && !slices.Contains(proposed.InLinks, source) {
					proposed.InLinks = append(proposed.InLinks, source)
				}
				var err error
				bookkeeping, err = beginWikiMetadataBookkeeping(tx, &proposed, false)
				if err != nil {
					return err
				}
			}
			if err := beforeWikiMCPMutation(tx, ctx); err != nil {
				return err
			}
			var page types.WikiPage
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("knowledge_base_id=? AND slug=?", kb, target).First(&page).Error; err != nil {
				return err
			}
			contains := slices.Contains(page.InLinks, source)
			if contains == add {
				return nil
			}
			manualSeal, err := readWikiManualSeal(tx, &page)
			if err != nil {
				return err
			}
			var originalSeal WikiMCPProvenance
			proved := false
			if p, ok := ctx.Value(wikiGenerationProofKey{}).(*wikiGenerationProof); ok {
				if err := tx.Where("page_id=?", page.ID).Take(&originalSeal).Error; err != nil {
					return err
				}
				if !isWikiManualSeal(&originalSeal) {
					if err := verifyWikiSeal(&page, p, &originalSeal, nil, true); err != nil {
						return err
					}
					proved = true
				}
			} else {
				seal, err := readUnchangedWikiSeal(tx, &page)
				if err != nil {
					return err
				}
				if seal != nil {
					originalSeal, proved = *seal, true
				}
			}
			if add {
				page.InLinks = append(page.InLinks, source)
			} else {
				page.InLinks = slices.DeleteFunc(page.InLinks, func(v string) bool { return v == source })
			}
			if err := tx.Model(&page).Updates(map[string]interface{}{
				"in_links": page.InLinks, "updated_at": time.Now(),
			}).Error; err != nil {
				return err
			}
			if err := sealWikiMCPMutation(tx, ctx, &page); err != nil {
				return err
			}
			if proved && originalSeal.PageSHA256 == wikiPageDigest(&page) {
				// Incoming links are outside the signed content. Restore the
				// exact current seal instead of adding unrelated producer inputs.
				if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&originalSeal).Error; err != nil {
					return err
				}
			}
			if err := restoreWikiManualBacklinkSeal(tx, &page, manualSeal); err != nil {
				return err
			}
			if bookkeeping != nil {
				var saved types.WikiPage
				if err := readWikiMetadataBookkeepingOutput(tx, bookkeeping, &saved); err != nil {
					return err
				}
				if err := finishWikiMetadataBookkeeping(tx, bookkeeping, &saved); err != nil {
					return err
				}
				finalCtx := types.WithLegacyReadScope(ctx)
				check := tx.WithContext(finalCtx).Session(&gorm.Session{NewDB: true})
				if err := check.Where("id=? AND tenant_id=? AND knowledge_base_id=?",
					saved.ID, saved.TenantID, saved.KnowledgeBaseID).Take(&saved).Error; err != nil {
					return err
				}
				return types.CheckLegacyReadScope(check)
			}
			return nil
		})
	})
}
