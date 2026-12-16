package repository

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func assetWikiUnsupportedKey(page *types.WikiPage, p *wikiGenerationProof, sources []string, snapshot string) string {
	versions, epochs := map[string]string{}, map[string]string{}
	for _, id := range sources {
		versions[id], epochs[id] = p.Sources[id], p.Epochs[id]
	}
	return wikiDigest([]any{page.ID, page.Version, page.BodyDependencyETag(), snapshot, versions, epochs})
}

func assetWikiRepairUnsupported(
	tx *gorm.DB, page *types.WikiPage, p *wikiGenerationProof, sources []string, snapshot string,
) (bool, error) {
	var n int64
	err := tx.Table("task_pending_ops").Where(
		"tenant_id=? AND scope='wiki_asset_unsupported' AND scope_id=? AND dedup_key=? AND op='unsupported'",
		page.TenantID, page.KnowledgeBaseID, assetWikiUnsupportedKey(page, p, sources, snapshot),
	).Count(&n).Error
	return n > 0, err
}

// RecordWikiAssetRepairUnsupported parks only this exact current source proof.
// No body, seal or hold changes. A source/nav/lifecycle change admits a new
// attempt, while unrelated uploads cannot endlessly rearm the same outcome.
func RecordWikiAssetRepairUnsupported(ctx context.Context, repo interfaces.WikiPageRepository, slug string) error {
	r, ok := repo.(*wikiPageRepository)
	p, _ := ctx.Value(wikiGenerationProofKey{}).(*wikiGenerationProof)
	s := preservingGeneration(ctx)
	if !ok || p == nil || s == nil {
		return ErrWikiMCPUnverified
	}
	s.mu.Lock()
	target, ok := s.refresh[slug]
	expected, stale := s.assetRepairs[target.PageID], s.stale[slug]
	s.mu.Unlock()
	if !ok || !target.AssetReconstruction || expected == "" {
		return ErrWikiMCPUnverified
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := lockAssetWikiRepair(ctx, tx); err != nil {
			return err
		}
		var page types.WikiPage
		query := "SELECT * FROM wiki_pages WHERE tenant_id=? AND knowledge_base_id=? AND id=? AND deleted_at IS NULL"
		if tx.Name() == "postgres" {
			query += " FOR UPDATE"
		}
		if err := tx.Raw(query, p.Tenant, p.KB, target.PageID).Scan(&page).Error; err != nil {
			return err
		}
		if page.ID == "" || wikiDigest(&page) != stale {
			return ErrWikiMCPInputsChanged
		}
		fresh, err := wikiDependencies(tx, p.KB, p)
		if err != nil {
			return err
		}
		if fresh.DependencySHA256 != p.DependencySHA256 || wikiDigest(fresh.Epochs) != wikiDigest(p.Epochs) {
			return ErrWikiMCPInputsChanged
		}
		holds, err := assetWikiHolds(tx, &page)
		if err != nil {
			return err
		}
		snapshot, err := assetWikiRepairSnapshot(tx, &page, target.Sources, holds)
		if err != nil {
			return err
		}
		if snapshot != expected {
			return ErrWikiMCPInputsChanged
		}
		payload, err := json.Marshal(WikiSinglePageRefreshTarget{
			PageID: page.ID, Slug: page.Slug, Version: page.Version, BodyETag: page.BodyDependencyETag(),
		})
		if err != nil {
			return err
		}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&types.TaskPendingOp{
			TenantID: p.Tenant, TaskType: "wiki:ingest", Scope: "wiki_asset_unsupported", ScopeID: p.KB,
			DedupKey: assetWikiUnsupportedKey(&page, p, target.Sources, snapshot), Op: "unsupported",
			Payload: payload, EnqueuedAt: time.Now().UTC(),
		}).Error; err != nil {
			return err
		}
		return retireAssetWikiRepairReceipt(tx, &page, "unsupported")
	})
}
