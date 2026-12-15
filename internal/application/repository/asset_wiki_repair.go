package repository

import (
	"context"
	"encoding/json"
	"sort"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Asset repair uses the ordinary derived-page reducer and durable pending ops.
// Only identities leave this private inspection; retained prose is never input.
type assetWikiHold struct {
	TrashRecordID string
	KnowledgeID   string
	PageVersion   int
	Version       int64
	State         string
	RestoredAt    *time.Time
}

func assetWikiHolds(tx *gorm.DB, page *types.WikiPage) ([]assetWikiHold, error) {
	var holds []assetWikiHold
	err := tx.Raw(`SELECT h.trash_record_id,h.knowledge_id,h.page_version,a.version,a.state,r.restored_at
FROM knowledge_asset_wiki_holds h
LEFT JOIN knowledge_asset_lifecycles a ON a.tenant_id=h.tenant_id AND a.knowledge_id=h.knowledge_id
LEFT JOIN knowledge_trash_records r ON r.tenant_id=h.tenant_id AND r.id=h.trash_record_id
WHERE h.tenant_id=? AND h.page_id=? AND h.resolved_at IS NULL
ORDER BY h.trash_record_id,h.knowledge_id`, page.TenantID, page.ID).Scan(&holds).Error
	return holds, err
}

// captureAssetWikiRepair is called before ordinary page admission. Even a
// currently valid seal cannot make a held body readable. Incomplete source
// authorization keeps the page held without blocking healthy sibling pages.
func captureAssetWikiRepair(tx *gorm.DB, page *types.WikiPage, proof *wikiGenerationProof,
	inputs map[string]bool, state *wikiPreservingGeneration,
) (bool, error) {
	if !types.AssetLifecycleGuardsEnabled(tx) {
		return false, nil
	}
	holds, err := assetWikiHolds(tx, page)
	if err != nil || len(holds) == 0 {
		return false, err
	}
	for _, hold := range holds {
		if hold.PageVersion != page.Version || hold.State != "active" || hold.RestoredAt == nil {
			return true, nil
		}
	}
	var seal WikiMCPProvenance
	if err := tx.Where("page_id=? AND tenant_id=? AND knowledge_base_id=?", page.ID, proof.Tenant, proof.KB).Take(&seal).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return true, nil
		}
		return true, err
	}
	if isWikiManualSeal(&seal) || verifyWikiSeal(page, proof, &seal, nil, false) != nil {
		return true, nil
	}
	target, err := wikiDerivedRefreshTarget(tx, page, proof)
	if err != nil {
		return true, err
	}
	trigger := false
	for _, id := range target.Sources {
		if proof.Sources[id] == "" || proof.EmptySources[id] {
			return true, nil
		}
		if err := types.CheckAssetDocumentRead(tx, id, proof.KB); err != nil {
			return true, nil
		}
		if inputs[id] {
			trigger = true
		}
	}
	if page.PageType == types.WikiPageTypeIndex {
		return true, nil
	}
	if !trigger {
		// A restore may have happened while its proof was incomplete. A later
		// healthy upload can durably schedule this exact repair without using
		// that unrelated upload as a substitute contributing source.
		if len(target.Sources) > 0 {
			return true, enqueueAssetWikiRepair(tx, page, target.Sources[0])
		}
		return true, nil
	}
	// The current batch can refresh a restored source even when a DIFFERENT
	// contributor changed while it was absent. Every contributor is re-proved.
	target.ChangedSources = nil
	for _, id := range target.Sources {
		if inputs[id] {
			target.ChangedSources = append(target.ChangedSources, id)
		}
	}
	if state.refresh == nil {
		state.refresh = map[string]WikiDerivedRefreshTarget{}
	}
	if state.assetRepairs == nil {
		state.assetRepairs = map[string]string{}
	}
	state.stale[page.Slug] = wikiDigest(page)
	state.refresh[page.Slug] = target
	snapshot, err := assetWikiRepairSnapshot(tx, page, target.Sources, holds)
	if err != nil {
		return true, err
	}
	state.assetRepairs[page.ID] = snapshot
	return true, nil
}

func assetWikiRepairSnapshot(tx *gorm.DB, page *types.WikiPage, sources []string, holds []assetWikiHold) (string, error) {
	var versions []struct {
		ID              string
		TenantID        uint64
		KnowledgeBaseID string
		Version         int64
		State           string
	}
	err := tx.Raw(`SELECT k.id,k.tenant_id,k.knowledge_base_id,COALESCE(a.version,0) AS version,COALESCE(a.state,'active') AS state
FROM knowledges k LEFT JOIN knowledge_asset_lifecycles a ON a.tenant_id=k.tenant_id AND a.knowledge_id=k.id
WHERE k.id IN ? AND k.tenant_id=? AND k.knowledge_base_id=? AND k.deleted_at IS NULL ORDER BY k.id`, sources, page.TenantID, page.KnowledgeBaseID).Scan(&versions).Error
	if err != nil {
		return "", err
	}
	if len(versions) != len(sources) {
		return "", ErrWikiMCPInputsChanged
	}
	return wikiDigest([]any{holds, versions}), nil
}

// Serialize with trash/restore and source epoch writers before checking the
// generation fence. These locks remain held through page and provenance commit.
func lockAssetWikiRepair(ctx context.Context, tx *gorm.DB) error {
	s := preservingGeneration(ctx)
	if s == nil || len(s.assetRepairs) == 0 {
		return nil
	}
	p, _ := ctx.Value(wikiGenerationProofKey{}).(*wikiGenerationProof)
	var anchor struct{ ID string }
	if err := tx.Table("knowledge_bases").Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=? AND tenant_id=?", p.KB, p.Tenant).Take(&anchor).Error; err != nil {
		return err
	}
	// Connector revocation is independent of document content epochs. Hold its
	// current authority rows too; a revoke cannot pass the final proof/commit gap.
	var authorities []struct{ ID string }
	if err := tx.Table("data_sources").Select("id").Clauses(clause.Locking{Strength: "UPDATE"}).Where("tenant_id=? AND knowledge_base_id=?", p.Tenant, p.KB).Order("id").Find(&authorities).Error; err != nil {
		return err
	}
	if err := tx.Table("feishu_legacy_resources").Select("id").Clauses(clause.Locking{Strength: "UPDATE"}).Where("tenant_id=? AND knowledge_base_id=?", p.Tenant, p.KB).Order("id").Find(&authorities).Error; err != nil {
		return err
	}
	ids := make([]string, 0, len(p.Sources))
	for id := range p.Sources {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var epochs []struct{ KnowledgeID string }
	return tx.Table("document_access_epochs").Select("knowledge_id").Clauses(clause.Locking{Strength: "UPDATE"}).Where("knowledge_id IN ?", ids).Order("knowledge_id").Find(&epochs).Error
}

// Called only inside the replacement transaction after the retained page CAS.
// The database guard requires settlement before row UPDATE; any subsequent
// write, checkpoint or seal failure rolls settlement back with the new body.
func settleAssetWikiRepair(ctx context.Context, tx *gorm.DB, previous, next *types.WikiPage) error {
	s := preservingGeneration(ctx)
	if s == nil || s.assetRepairs[previous.ID] == "" {
		return nil
	}
	holds, err := assetWikiHolds(tx, previous)
	if err != nil {
		return err
	}
	snapshot, err := assetWikiRepairSnapshot(tx, previous, s.refresh[previous.Slug].Sources, holds)
	if err != nil {
		return err
	}
	if snapshot != s.assetRepairs[previous.ID] {
		return ErrWikiMCPInputsChanged
	}
	p, _ := ctx.Value(wikiGenerationProofKey{}).(*wikiGenerationProof)
	fresh, err := wikiDependencies(tx, p.KB, p)
	if err != nil {
		return err
	}
	if fresh.DependencySHA256 != p.DependencySHA256 || wikiDigest(fresh.Epochs) != wikiDigest(p.Epochs) {
		return ErrWikiMCPInputsChanged
	}
	// Regeneration must preserve the complete contributor set. Caller supplied
	// citations cannot drop a private/revoked source to authorize its old prose.
	if wikiDigest(previous.SourceRefs) != wikiDigest(next.SourceRefs) || next.Content == "" {
		return ErrWikiMCPUnverified
	}
	for _, id := range s.refresh[previous.Slug].Sources {
		if fresh.Sources[id] == "" || fresh.EmptySources[id] {
			return ErrWikiMCPUnverified
		}
		if err := types.CheckAssetDocumentRead(tx, id, p.KB); err != nil {
			return err
		}
	}
	// A held repair has no safe historical browser presentation. Publish its
	// reviewed replacement in this same transaction, rather than releasing the
	// hold during a draft/finalize gap. Ordinary drafts keep their batch path.
	if next.Status == types.WikiPageStatusDraft {
		next.Status = types.WikiPageStatusPublished
	}
	if err := tx.Table("knowledge_asset_wiki_holds").Where("tenant_id=? AND page_id=? AND page_version=? AND resolved_at IS NULL", previous.TenantID, previous.ID, previous.Version).Update("resolved_at", time.Now().UTC()).Error; err != nil {
		return err
	}
	// Browser snapshots contain the retired body. They must not become visible
	// once this hold settles, including when the replacement starts as draft.
	// The original row remains retained in its protected revision instead.
	if err := wikiPublishedSnapshots(tx, previous.TenantID, previous.KnowledgeBaseID, previous.ID).Delete(&types.TaskPendingOp{}).Error; err != nil {
		return err
	}
	key := wikiDigest([]any{previous.ID, previous.Version, previous.BodyDependencyETag()})
	return tx.Table("task_pending_ops").Where("tenant_id=? AND scope='wiki_asset_repair' AND scope_id=? AND dedup_key=? AND op='repair'", previous.TenantID, previous.KnowledgeBaseID, key).Update("op", "repaired").Error
}

// enqueueAssetWikiRepair retains exact page/version evidence in the existing
// outbox. An ordinary ingest row wakes the existing reducer; it never replaces
// an original business operation or acquires a document parse slot.
func enqueueAssetWikiRepair(tx *gorm.DB, page *types.WikiPage, source string) error {
	key := wikiDigest([]any{page.ID, page.Version, page.BodyDependencyETag()})
	var count int64
	if err := tx.Table("task_pending_ops").Where("tenant_id=? AND scope='wiki_asset_repair' AND scope_id=? AND dedup_key=?", page.TenantID, page.KnowledgeBaseID, key).Count(&count).Error; err != nil {
		return err
	}
	if count == 0 {
		raw, _ := json.Marshal(WikiSinglePageRefreshTarget{PageID: page.ID, Slug: page.Slug, Version: page.Version, BodyETag: page.BodyDependencyETag()})
		if err := tx.Create(&types.TaskPendingOp{TenantID: page.TenantID, TaskType: "wiki:ingest", Scope: "wiki_asset_repair", ScopeID: page.KnowledgeBaseID, Op: "repair", DedupKey: key, Payload: raw, EnqueuedAt: time.Now().UTC()}).Error; err != nil {
			return err
		}
	}
	if err := tx.Table("task_pending_ops").Where("tenant_id=? AND scope='knowledge_base' AND scope_id=? AND task_type='wiki:ingest' AND dedup_key=?", page.TenantID, page.KnowledgeBaseID, source).Count(&count).Error; err != nil {
		return err
	}
	if count != 0 {
		return nil
	}
	var attempt int
	if err := tx.Table("knowledge_processing_spans").Select("COALESCE(MAX(attempt),0)").Where("knowledge_id=?", source).Scan(&attempt).Error; err != nil {
		return err
	}
	raw, _ := json.Marshal(map[string]any{"op": "ingest", "knowledge_id": source, "attempt": attempt, "derived_refresh_only": true, "language": "zh-CN"})
	return tx.Create(&types.TaskPendingOp{TenantID: page.TenantID, TaskType: "wiki:ingest", Scope: "knowledge_base", ScopeID: page.KnowledgeBaseID, Op: "ingest", DedupKey: source, Payload: raw, EnqueuedAt: time.Now().UTC()}).Error
}
