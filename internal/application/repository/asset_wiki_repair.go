package repository

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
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
	ResolvedAt    *time.Time
}

func assetWikiHolds(tx *gorm.DB, page *types.WikiPage) ([]assetWikiHold, error) {
	var holds []assetWikiHold
	err := tx.Raw(`SELECT h.trash_record_id,h.knowledge_id,h.page_version,a.version,a.state,r.restored_at,h.resolved_at
FROM knowledge_asset_wiki_holds h
LEFT JOIN knowledge_asset_lifecycles a ON a.tenant_id=h.tenant_id AND a.knowledge_id=h.knowledge_id
LEFT JOIN knowledge_trash_records r ON r.tenant_id=h.tenant_id AND r.id=h.trash_record_id
WHERE h.tenant_id=? AND h.page_id=?
ORDER BY h.trash_record_id,h.knowledge_id`, page.TenantID, page.ID).Scan(&holds).Error
	return holds, err
}

// A settled generated page still needs the complete current metadata proof on
// restart. Bind that proof to the existing generation transaction; no selected
// context or receipt escapes the snapshot's final source/authority checks.
func checkSettledGeneratedWikiMetadata(tx *gorm.DB, page *types.WikiPage, capture *wikiSelectedCapture) error {
	if capture == nil || !wikiSamePool(tx.Statement.ConnPool, capture.db.Statement.ConnPool) {
		return ErrWikiMCPUnverified
	}
	if err := capture.enter(); err != nil {
		return err
	}
	return types.WithWikiAssetMetadataSnapshot(tx.Statement.Context, tx, func(scoped context.Context) error {
		query := tx.WithContext(scoped).Model(&types.WikiPage{}).Where(
			"wiki_pages.id=? AND wiki_pages.tenant_id=? AND wiki_pages.knowledge_base_id=? AND wiki_pages.version=?",
			page.ID, page.TenantID, page.KnowledgeBaseID, page.Version,
		)
		// The ordinary serving predicate can hide the whole KB because an
		// unrelated historical source is revoked. Prove CURRENT producer
		// inputs first, then use the existing exact-page metadata compositor.
		before := func(work *gorm.DB, current *types.WikiPage) error {
			seal, versions, err := readWikiMetadataSeal(work, work, current)
			if err != nil {
				return err
			}
			if isWikiManualSeal(seal) {
				return types.ErrAssetNotVisible
			}
			ids, err := wikiSelectedSealSources(seal.SourceVersions)
			if err != nil {
				return err
			}
			if err := reserveWikiMetadataSourceInputsWithBudget(capture.db, work, current.TenantID, current.KnowledgeBaseID, ids); err != nil {
				return err
			}
			fresh, err := capture.currentSources(current, ids)
			if err != nil {
				return err
			}
			for id, version := range versions {
				if fresh.Sources[id] != version {
					return ErrWikiMCPInputsChanged
				}
			}
			if err := verifyWikiSeal(current, fresh, seal, ids, true); err != nil {
				return err
			}
			return verifyWikiMetadataSealUnchanged(work, work, current, seal)
		}
		prepared, err := types.PrepareWikiMetadataReadVerifiedPages(query, "wiki_pages", []*types.WikiPage{page},
			before, verifyWikiMetadataSelectionSource, verifyWikiMetadataSelectionSource)
		if err != nil {
			return err
		}
		// An empty prepared selection cannot attest the page. This checks its
		// exact row digest against the genuinely verified selected receipt.
		return types.CheckWikiAssetMetadataAttestation(prepared, page)
	}, access.WikiReadIdentity)
}

// captureAssetWikiRepair is called before ordinary page admission. Even a
// currently valid seal cannot make a held body readable. Incomplete source
// authorization keeps the page held without blocking healthy sibling pages.
func captureAssetWikiRepair(tx *gorm.DB, page *types.WikiPage, proof *wikiGenerationProof,
	inputs map[string]bool, state *wikiPreservingGeneration, capture *wikiSelectedCapture,
) (bool, error) {
	if !types.AssetLifecycleGuardsEnabled(tx) {
		return false, nil
	}
	holds, err := assetWikiHolds(tx, page)
	if err != nil || len(holds) == 0 {
		return false, err
	}
	generatedIndex := page.PageType == types.WikiPageTypeIndex &&
		page.LastEditSource == types.WikiEditSourcePipeline &&
		page.LastEditorID == ""
	unresolved := false
	for _, hold := range holds {
		unresolved = unresolved || hold.ResolvedAt == nil
	}
	if !unresolved && !generatedIndex {
		needsMetadata := false
		affected, err := types.WikiAssetMetadataAffected(tx, page)
		if err != nil {
			return true, err
		}
		if affected {
			var err error
			if tx.Name() == "sqlite" && page.LastEditSource == types.WikiEditSourcePipeline && page.LastEditorID == "" {
				err = checkSettledGeneratedWikiMetadata(tx, page, capture)
			} else {
				err = types.CheckWikiAssetMetadataAttestation(tx, page)
			}
			if err != nil && !WikiLinkReadDenied(err) {
				return true, err
			}
			needsMetadata = err != nil
		}
		var pending int64
		key := wikiDigest([]any{page.ID, page.Version, page.BodyDependencyETag()})
		if err := tx.Table("task_pending_ops").Where("tenant_id=? AND scope='wiki_asset_repair' AND scope_id=? AND "+
			"dedup_key=? AND op='repair'", page.TenantID, page.KnowledgeBaseID, key).Count(&pending).Error; err != nil {
			return true, err
		}
		present := map[string]bool{}
		for _, ref := range page.SourceRefs {
			present[types.WikiSourceKnowledgeID(ref)] = true
		}
		rejoining := false
		for _, hold := range holds {
			rejoining = rejoining || inputs[hold.KnowledgeID] && !present[hold.KnowledgeID]
		}
		if pending == 0 && !rejoining && !needsMetadata {
			return false, nil
		}
	}
	for _, hold := range holds {
		if hold.PageVersion > page.Version {
			return true, nil
		}
	}
	var seal WikiMCPProvenance
	sealErr := tx.Where(
		"page_id=? AND tenant_id=? AND knowledge_base_id=?",
		page.ID,
		proof.Tenant,
		proof.KB,
	).Take(&seal).Error
	if page.LastEditorID != "" ||
		page.LastEditSource == types.WikiEditSourceUser ||
		page.LastEditSource == types.WikiEditSourceAgent ||
		page.LastEditSource == types.WikiEditSourceRevert ||
		page.PageType == types.WikiPageTypeIndex &&
			!generatedIndex {
		return true, nil
	}
	if sealErr != nil && (!errors.Is(sealErr, gorm.ErrRecordNotFound) || !generatedIndex) {
		if errors.Is(sealErr, gorm.ErrRecordNotFound) {
			return true, nil
		}
		return true, sealErr
	}
	if !errors.Is(
		sealErr,
		gorm.ErrRecordNotFound,
	) && (isWikiManualSeal(&seal) || verifyWikiSeal(
		page,
		proof,
		&seal,
		nil,
		false,
	) != nil) {
		return true, nil
	}
	var target WikiDerivedRefreshTarget
	if sealErr == nil {
		target, err = wikiDerivedRefreshTarget(tx, page, proof)
		if err != nil {
			return true, err
		}
	} else {
		target = WikiDerivedRefreshTarget{
			PageID:                  page.ID,
			Slug:                    page.Slug,
			Title:                   page.Title,
			PageType:                page.PageType,
			Version:                 page.Version,
			BodyETag:                page.BodyDependencyETag(),
			EditSource:              page.LastEditSource,
			FreshFromVerifiedSource: true,
		}
	}
	// Original contributions stay in immutable holds/revisions. The output
	// closure is assembled independently from currently valid sources only.
	origins := map[string]bool{}
	for _, id := range target.Sources {
		origins[id] = true
	}
	for _, hold := range holds {
		origins[hold.KnowledgeID] = true
	}
	if generatedIndex {
		for id := range proof.Sources {
			if !proof.EmptySources[id] {
				origins[id] = true
			}
		}
	}
	target.OriginalSources = nil
	for id := range origins {
		if generatedIndex && proof.Sources[id] != "" && proof.EmptySources[id] {
			continue // A verified empty source supplies no index prose.
		}
		target.OriginalSources = append(target.OriginalSources, id)
	}
	sort.Strings(target.OriginalSources)
	target.Sources = nil
	target.SourceRefs = nil
	trigger := false
	for id := range origins {
		if generatedIndex && proof.Sources[id] != "" && proof.EmptySources[id] {
			continue
		}
		withdrawn, err := assetWikiSourceWithdrawn(tx, proof.Tenant, proof.KB, id)
		if err != nil {
			return true, err
		}
		if withdrawn {
			continue
		}
		if proof.Sources[id] == "" || proof.EmptySources[id] {
			return true, nil // absent scoped/private/temporary proof is NOT a global withdrawal
		}
		if err := types.CheckAssetDocumentRead(tx, id, proof.KB); err != nil {
			if errors.Is(err, types.ErrAssetNotVisible) || errors.Is(err, types.ErrLegacySourceRestricted) {
				return true, nil
			}
			return true, err
		}
		target.Sources = append(target.Sources, id)
		if inputs[id] {
			trigger = true
		}
	}
	sort.Strings(target.Sources)
	for _, id := range target.Sources {
		target.SourceRefs = append(target.SourceRefs, id)
	}
	if len(target.Sources) == 0 {
		return true, nil
	}
	snapshot, err := assetWikiRepairSnapshotSelected(tx, page, target.Sources, holds, capture)
	if errors.Is(err, errAssetWikiNavigationUnsupported) {
		return true, nil // Only this unsupported page stays held; healthy work proceeds.
	}
	if err != nil {
		return true, err
	}
	unsupported, err := assetWikiRepairUnsupported(tx, page, proof, target.Sources, snapshot)
	if err != nil {
		return true, err
	}
	if unsupported {
		return true, nil
	}
	if !trigger && !generatedIndex {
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
	// The old seal authenticates retained history, not metadata under this
	// newly verified source closure. Reconstruct without inherited aliases or
	// metadata; preserving publication still retains the protected revision.
	target.FreshFromVerifiedSource = true
	target.AssetReconstruction = true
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
	target.Title = "" // Retained display text must not enter previews/fallback logs either.
	if _, name, ok := strings.Cut(page.Slug, "/"); ok && page.PageType != types.WikiPageTypeSummary {
		target.VerifiedSubject = assetWikiPhrase(name)
	}
	state.stale[page.Slug] = wikiDigest(page)
	state.refresh[page.Slug] = target
	state.assetRepairs[page.ID] = snapshot
	return true, nil
}

// Only persisted global withdrawal can remove an original contributor from a
// freshly regenerated body. This metadata-only query does not depend on the
// triggering user's/key's visibility and never reads source text or credentials.
func assetWikiSourceWithdrawn(tx *gorm.DB, tenant uint64, kb, id string) (bool, error) {
	source := "CASE WHEN json_valid(k.metadata) THEN json_extract(k.metadata,'$.datasource_id') ELSE NULL END"
	if tx.Name() == "postgres" {
		source = "k.metadata->>'datasource_id'"
	}
	var row struct {
		ID        string
		Withdrawn bool
	}
	err := tx.Raw("SELECT k.id, (k.deleted_at IS NOT NULL OR "+
		"COALESCE(a.state,'active') IN "+
		"('trashed','archived','revoked')\n"+
		"OR EXISTS(SELECT 1 FROM feishu_legacy_resources r WHERE "+
		"r.tenant_id=k.tenant_id AND "+
		"r.knowledge_base_id=k.knowledge_base_id AND "+
		"r.knowledge_id=k.id AND r.state='revoked')\n"+
		"OR EXISTS(SELECT 1 FROM data_sources d WHERE "+
		"d.tenant_id=k.tenant_id AND "+
		"d.knowledge_base_id=k.knowledge_base_id AND d.id=("+source+
		") AND d.legacy_access_state='revoked')) AS withdrawn\n"+
		"FROM knowledges k LEFT JOIN knowledge_asset_lifecycles a ON "+
		"a.tenant_id=k.tenant_id AND a.knowledge_id=k.id\n"+
		"WHERE k.tenant_id=? AND k.id=? AND k.knowledge_base_id=?", tenant, id, kb).Scan(&row).Error
	if err != nil {
		return false, err
	}
	// A moved/missing identity is ambiguous; keep the original contribution
	// held rather than treating loss of this KB binding as permission to drop it.
	return row.ID != "" && row.Withdrawn, nil
}

func assetWikiRepairSnapshot(
	tx *gorm.DB,
	page *types.WikiPage,
	sources []string,
	holds []assetWikiHold,
) (
	string,
	error,
) {
	return assetWikiRepairSnapshotSelected(tx, page, sources, holds, nil)
}

// The optional capture belongs only to the selected generation transaction.
// Publication and ordinary preserving reads retain their original proof path.
func assetWikiRepairSnapshotSelected(tx *gorm.DB, page *types.WikiPage, sources []string,
	holds []assetWikiHold, capture *wikiSelectedCapture,
) (string, error) {
	var versions []struct {
		ID              string
		TenantID        uint64
		KnowledgeBaseID string
		Version         int64
		State           string
	}
	err := tx.Raw("SELECT k.id,k.tenant_id,k.knowledge_base_id,COALESCE(a.version,"+
		"0) AS version,COALESCE(a.state,'active') AS state\n"+
		"FROM knowledges k LEFT JOIN knowledge_asset_lifecycles a ON "+
		"a.tenant_id=k.tenant_id AND a.knowledge_id=k.id\n"+
		"WHERE k.id IN ? AND k.tenant_id=? AND k.knowledge_base_id=? "+
		"AND k.deleted_at IS NULL ORDER BY k.id", sources, page.TenantID, page.KnowledgeBaseID).Scan(&versions).Error
	if err != nil {
		return "", err
	}
	if len(versions) != len(sources) {
		return "", ErrWikiMCPInputsChanged
	}
	navigation, err := assetWikiRepairNavigationSelected(tx, page, sources, capture)
	if err != nil {
		return "", err
	}
	return wikiDigest([]any{holds, versions, navigation}), nil
}

// Serialize with trash/restore and source epoch writers before checking the
// generation fence. These locks remain held through page and provenance commit.
func lockAssetWikiRepair(ctx context.Context, tx *gorm.DB) error {
	s := preservingGeneration(ctx)
	if s == nil || len(s.assetRepairs) == 0 {
		return nil
	}
	p, _ := ctx.Value(wikiGenerationProofKey{}).(*wikiGenerationProof)
	if p == nil || p.Tenant == 0 || p.KB == "" || len(p.Sources) == 0 {
		return ErrWikiMCPUnverified
	}
	ids := make([]string, 0, len(p.Sources))
	for id := range p.Sources {
		ids = append(ids, id)
	}
	return lockWikiAssetAuthority(tx, p.Tenant, p.KB, ids)
}

// Shared only by asset reconstruction and exact fresh-receipt bookkeeping.
// Acquiring these locks confers no authority. Both callers independently
// revalidate their complete source/receipt sets AFTER this established order.
func lockWikiAssetAuthority(tx *gorm.DB, tenant uint64, kb string, ids []string) error {
	if tenant == 0 || kb == "" || len(ids) == 0 || len(ids) > 2048 {
		return ErrWikiMCPUnverified
	}
	ids = append([]string(nil), ids...)
	sort.Strings(ids)
	for i, id := range ids {
		if id == "" || len(id) > 36 || i > 0 && ids[i-1] == id {
			return ErrWikiMCPUnverified
		}
	}
	// Connector revocation is independent of document content epochs. Hold its
	// current authority rows too; a revoke cannot pass the final proof/commit gap.
	// Match connector publication's source -> resource -> KB -> epoch order.
	var authorities []struct{ ID string }
	if err := tx.Table("data_sources").Select("id").Clauses(clause.Locking{
		Strength: "UPDATE",
	}).Where(
		"tenant_id=? AND knowledge_base_id=?",
		tenant,
		kb,
	).Order("id").Find(&authorities).Error; err != nil {
		return err
	}
	if err := tx.Table("feishu_legacy_resources").Select("id").Clauses(clause.Locking{
		Strength: "UPDATE",
	}).Where(
		"tenant_id=? AND knowledge_base_id=?",
		tenant,
		kb,
	).Order("id").Find(&authorities).Error; err != nil {
		return err
	}
	var anchor struct{ ID string }
	if err := tx.Table("knowledge_bases").Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id=? AND tenant_id=?", kb, tenant).Take(&anchor).Error; err != nil {
		return err
	}
	var epochs []struct{ KnowledgeID string }
	return tx.Table("document_access_epochs").Select("knowledge_id").Clauses(clause.Locking{
		Strength: "UPDATE",
	}).Where(
		"knowledge_id IN ?",
		ids,
	).Order("knowledge_id").Find(&epochs).Error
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
	// Only this server-captured current contributor set can authorize the NEW
	// body. Original contributors remain in immutable holds/revision evidence.
	expected := s.refresh[previous.Slug]
	if previous.PageType != types.WikiPageTypeIndex && wikiDigest(
		assetWikiContributorIDs(expected.SourceRefs),
	) != wikiDigest(
		assetWikiContributorIDs(next.SourceRefs),
	) || next.Content == "" {
		return ErrWikiMCPUnverified
	}
	current := map[string]bool{}
	for _, id := range expected.Sources {
		current[id] = true
	}
	for _, id := range expected.OriginalSources {
		if previous.PageType == types.WikiPageTypeIndex && fresh.Sources[id] != "" && fresh.EmptySources[id] {
			continue // Its current empty version/epoch was independently revalidated above.
		}
		withdrawn, err := assetWikiSourceWithdrawn(tx, p.Tenant, p.KB, id)
		if err != nil {
			return err
		}
		if current[id] && withdrawn || !current[id] && !withdrawn {
			return ErrWikiMCPInputsChanged
		}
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
	if err := tx.Table("knowledge_asset_wiki_holds").Where(
		"tenant_id=? AND page_id=? AND page_version<=? AND resolved_at IS NULL",
		previous.TenantID,
		previous.ID,
		previous.Version,
	).Update(
		"resolved_at",
		time.Now().UTC(),
	).Error; err != nil {
		return err
	}
	// Browser snapshots contain the retired body. They must not become visible
	// once this hold settles, including when the replacement starts as draft.
	// The original row remains retained in its protected revision instead.
	if err := wikiPublishedSnapshots(
		tx,
		previous.TenantID,
		previous.KnowledgeBaseID,
		previous.ID,
	).Delete(&types.TaskPendingOp{}).Error; err != nil {
		return err
	}
	key := wikiDigest([]any{previous.ID, previous.Version, previous.BodyDependencyETag()})
	return tx.Table("task_pending_ops").Where("tenant_id=? AND scope='wiki_asset_repair' AND scope_id=? AND "+
		"dedup_key=? AND op='repair'", previous.TenantID, previous.KnowledgeBaseID, key).Update("op", "repaired").Error
}

func assetWikiContributorIDs(refs types.StringArray) []string {
	set := map[string]bool{}
	for _, ref := range refs {
		set[types.WikiSourceKnowledgeID(ref)] = true
	}
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// enqueueAssetWikiRepair retains exact page/version evidence in the existing
// outbox. An ordinary ingest row wakes the existing reducer; it never replaces
// an original business operation or acquires a document parse slot.
func enqueueAssetWikiRepair(tx *gorm.DB, page *types.WikiPage, source string) error {
	key := wikiDigest([]any{page.ID, page.Version, page.BodyDependencyETag()})
	var count int64
	if err := tx.Table("task_pending_ops").Where(
		"tenant_id=? AND scope='wiki_asset_repair' AND scope_id=? AND dedup_key=?",
		page.TenantID,
		page.KnowledgeBaseID,
		key,
	).Count(&count).Error; err != nil {
		return err
	}
	if count == 0 {
		raw, _ := json.Marshal(
			WikiSinglePageRefreshTarget{
				PageID:   page.ID,
				Slug:     page.Slug,
				Version:  page.Version,
				BodyETag: page.BodyDependencyETag(),
			},
		)
		if err := tx.Create(
			&types.TaskPendingOp{
				TenantID:   page.TenantID,
				TaskType:   "wiki:ingest",
				Scope:      "wiki_asset_repair",
				ScopeID:    page.KnowledgeBaseID,
				Op:         "repair",
				DedupKey:   key,
				Payload:    raw,
				EnqueuedAt: time.Now().UTC(),
			},
		).Error; err != nil {
			return err
		}
	}
	if page.PageType == types.WikiPageTypeIndex {
		var pending int64
		if err := tx.Table("task_pending_ops").Where(
			"tenant_id=? AND scope='knowledge_base' AND scope_id=? AND task_type='wiki:finalize' AND dedup_key=?",
			page.TenantID, page.KnowledgeBaseID, "asset_index:"+key).Count(&pending).Error; err != nil {
			return err
		}
		if pending == 0 {
			if err := tx.Create(
				&types.TaskPendingOp{
					TenantID:   page.TenantID,
					TaskType:   "wiki:finalize",
					Scope:      "knowledge_base",
					ScopeID:    page.KnowledgeBaseID,
					Op:         "change",
					DedupKey:   "asset_index:" + key,
					Payload:    []byte(`{"change":{"action":"added"}}`),
					EnqueuedAt: time.Now().UTC(),
				},
			).Error; err != nil {
				return err
			}
		}
	}
	if err := tx.Table("task_pending_ops").Where(
		"tenant_id=? AND scope='knowledge_base' AND scope_id=? AND "+
			"task_type='wiki:ingest' AND dedup_key=?",
		page.TenantID,
		page.KnowledgeBaseID,
		source,
	).Count(&count).Error; err != nil {
		return err
	}
	if count != 0 {
		return nil
	}
	var attempt int
	if err := tx.Table("knowledge_processing_spans").Select("COALESCE(MAX(attempt),0)").Where(
		"knowledge_id=?",
		source,
	).Scan(&attempt).Error; err != nil {
		return err
	}
	raw, _ := json.Marshal(
		map[string]any{
			"op":                   "ingest",
			"knowledge_id":         source,
			"attempt":              attempt,
			"derived_refresh_only": true,
			"language":             "zh-CN",
		},
	)
	return tx.Create(
		&types.TaskPendingOp{
			TenantID:   page.TenantID,
			TaskType:   "wiki:ingest",
			Scope:      "knowledge_base",
			ScopeID:    page.KnowledgeBaseID,
			Op:         "ingest",
			DedupKey:   source,
			Payload:    raw,
			EnqueuedAt: time.Now().UTC(),
		},
	).Error
}

// QueueAssetWikiRepairs runs in the existing trash transaction. It schedules
// only current valid contributors; governance callers receive no body or grant.
func QueueAssetWikiRepairs(ctx context.Context, tx *gorm.DB, tenant uint64, kb, knowledge string) error {
	if !types.AssetLifecycleGuardsEnabled(tx) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	tx = tx.WithContext(ctx)
	var pages []*types.WikiPage
	if err := tx.Raw(
		"SELECT p.* FROM wiki_pages p WHERE p.tenant_id=? AND "+
			"p.knowledge_base_id=? AND p.deleted_at IS NULL AND "+
			"EXISTS(SELECT 1 FROM knowledge_asset_wiki_holds h WHERE "+
			"h.tenant_id=p.tenant_id AND h.page_id=p.id AND "+
			"h.knowledge_id=? AND h.resolved_at IS NULL) ORDER BY p.id LIMIT ?",
		tenant,
		kb,
		knowledge,
		wikiMCPMaxPages+1,
	).Scan(&pages).Error; err != nil {
		return err
	}
	if len(pages) == 0 || len(pages) > wikiMCPMaxPages {
		return ctx.Err()
	}
	return queueAssetWikiRepairPages(ctx, tx, tenant, kb, pages)
}

func queueAssetWikiRepairPages(
	ctx context.Context, tx *gorm.DB, tenant uint64, kb string, pages []*types.WikiPage,
) error {
	candidates := map[string]bool{}
	for _, page := range pages {
		for _, ref := range page.SourceRefs {
			candidates[types.WikiSourceKnowledgeID(ref)] = true
		}
		holds, err := assetWikiHolds(tx.WithContext(ctx), page)
		if err != nil {
			return err
		}
		for _, hold := range holds {
			candidates[hold.KnowledgeID] = true
		}
		var seal WikiMCPProvenance
		err = tx.WithContext(ctx).Where("page_id=? AND tenant_id=?", page.ID, tenant).Take(&seal).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err == nil && !isWikiManualSeal(&seal) {
			var versions map[string]string
			if json.Unmarshal([]byte(seal.SourceVersions), &versions) == nil {
				for id := range versions {
					candidates[id] = true
				}
			}
		}
	}
	delete(candidates, "")
	if len(candidates) == 0 || len(candidates) > 2048 {
		return ctx.Err() // An oversized closure stays held; ordinary trash still succeeds.
	}
	_, proof, err := selectWikiInputsWithin(tx.WithContext(ctx), kb, tenant, true, candidates)
	if err != nil {
		return err
	}
	if len(proof.Sources) == 0 {
		return nil
	}
	state := &wikiPreservingGeneration{stale: map[string]string{}, refresh: map[string]WikiDerivedRefreshTarget{}}
	for _, page := range pages {
		if _, err := captureAssetWikiRepair(tx, page, proof, nil, state, nil); err != nil {
			return err
		}
		if t, ok := state.refresh[page.Slug]; ok && page.PageType == types.WikiPageTypeIndex && len(t.Sources) > 0 {
			if err := enqueueAssetWikiRepair(tx, page, t.Sources[0]); err != nil {
				return err
			}
		}
	}
	return nil
}

// WikiAssetRetentionActive selects the existing per-document proof engine for
// lifecycle-affected KBs. It grants no document or page read permission.
func WikiAssetRetentionActive(ctx context.Context, repo interfaces.WikiPageRepository, kb string) (bool, error) {
	r, ok := repo.(*wikiPageRepository)
	if !ok {
		return false, ErrWikiMCPUnverified
	}
	if !types.AssetLifecycleGuardsEnabled(r.db) {
		return false, nil
	}
	var n int64
	err := r.db.WithContext(ctx).Table("knowledge_asset_wiki_holds h").Joins(
		"JOIN wiki_pages p ON p.id=h.page_id AND p.tenant_id=h.tenant_id",
	).Where(
		"p.knowledge_base_id=? AND p.deleted_at IS NULL",
		kb,
	).Count(&n).Error
	return n > 0, err
}

// WikiAssetGenerationProofRequired keeps ordinary generation on independently
// verified inputs while persisted source restrictions outlive retained pages.
// This is producer admission metadata, never a serving or source-read grant.
func WikiAssetGenerationProofRequired(
	ctx context.Context, repo interfaces.WikiPageRepository, kb string,
) (bool, error) {
	active, err := WikiAssetRetentionActive(ctx, repo, kb)
	if err != nil || active {
		return active, err
	}
	r, ok := repo.(*wikiPageRepository)
	if !ok {
		return false, ErrWikiMCPUnverified
	}
	if !types.AssetLifecycleGuardsEnabled(r.db) {
		return false, nil
	}
	var restricted bool
	err = r.db.WithContext(ctx).Raw(`SELECT
EXISTS(SELECT 1 FROM data_sources d JOIN knowledge_bases kb ON kb.id=d.knowledge_base_id AND kb.tenant_id=d.tenant_id
 WHERE kb.id=? AND d.legacy_access_state IN ('hold','revoked')) OR
EXISTS(SELECT 1 FROM feishu_legacy_resources r JOIN knowledge_bases kb
 ON kb.id=r.knowledge_base_id AND kb.tenant_id=r.tenant_id WHERE kb.id=? AND r.state IN ('hold','revoked'))`,
		kb, kb).Scan(&restricted).Error
	return restricted, err
}

// WikiAssetIndexTarget returns a body-free server target, never the retained
// introduction. held=true with nil target denotes a human/unknown origin that
// automatic finalization must preserve without blocking unrelated work.
func WikiAssetIndexTarget(
	ctx context.Context,
	repo interfaces.WikiPageRepository,
	kb string,
) (
	*types.WikiPage,
	bool,
	error,
) {
	r, ok := repo.(*wikiPageRepository)
	if !ok || !types.AssetLifecycleGuardsEnabled(r.db) {
		return nil, false, nil
	}
	s := preservingGeneration(ctx)
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if t, ok := s.refresh["index"]; ok && s.assetRepairs[t.PageID] != "" && s.stale[t.Slug] != "" {
			return &types.WikiPage{
				ID:              t.PageID,
				TenantID:        wikiAssetTenant(ctx),
				KnowledgeBaseID: kb,
				Slug:            t.Slug,
				Title:           "Index", // Server structural label, never the held index title.
				PageType:        t.PageType,
				Version:         t.Version,
				LastEditSource:  types.WikiEditSourcePipeline,
				Status:          types.WikiPageStatusPublished,
			}, true, nil
		}
	}
	var n int64
	query := "SELECT COUNT(*) FROM wiki_pages p JOIN " +
		"knowledge_asset_wiki_holds h ON h.page_id=p.id AND " +
		"h.tenant_id=p.tenant_id WHERE p.knowledge_base_id=? AND " +
		"p.slug='index' AND p.deleted_at IS NULL AND h.resolved_at IS NULL"
	args := []any{kb}
	if tenant, ok := types.TenantIDFromContext(ctx); ok {
		query += " AND p.tenant_id=?"
		args = append(args, tenant)
	}
	err := r.db.WithContext(ctx).Raw(query, args...).Scan(&n).Error
	return nil, n > 0, err
}

func wikiAssetTenant(ctx context.Context) uint64 {
	p, _ := ctx.Value(wikiGenerationProofKey{}).(*wikiGenerationProof)
	if p != nil {
		return p.Tenant
	}
	return 0
}

// WikiAssetIndexInputs admits complete currently sealed page inputs, then
// explicitly traces their source closure. No old index/title/change queue text
// participates in the new publication proof.
func WikiAssetIndexInputs(
	ctx context.Context,
	repo interfaces.WikiPageRepository,
	kb string,
) (
	[]*types.WikiPage,
	types.StringArray,
	error,
) {
	r, ok := repo.(*wikiPageRepository)
	p, _ := ctx.Value(wikiGenerationProofKey{}).(*wikiGenerationProof)
	if !ok || p == nil || p.KB != kb {
		return nil, nil, ErrWikiMCPUnverified
	}
	var pages []*types.WikiPage
	// Match the existing index-introduction cap in SQL, before loading bodies
	// for seal verification; large KBs never become an unbounded repair read.
	if err := r.db.WithContext(ctx).Where(
		"knowledge_base_id=? AND tenant_id=? AND page_type=? AND status IN ?",
		kb,
		p.Tenant,
		types.WikiPageTypeSummary,
		[]string{
			types.WikiPageStatusPublished,
			types.WikiPageStatusDraft,
		},
	).Order("updated_at DESC,id").Limit(200).Find(&pages).Error; err != nil {
		return nil, nil, err
	}
	var out []*types.WikiPage
	sources := map[string]bool{}
	for _, page := range pages {
		if page.Status != types.WikiPageStatusPublished && page.Status != types.WikiPageStatusDraft {
			continue
		}
		var seal WikiMCPProvenance
		if err := r.db.WithContext(ctx).Where(
			"page_id=? AND tenant_id=? AND knowledge_base_id=?",
			page.ID,
			p.Tenant,
			kb,
		).Take(&seal).Error; err != nil {
			return nil, nil, err
		}
		if isWikiManualSeal(&seal) {
			continue
		}
		if err := verifyWikiSeal(page, p, &seal, nil, true); err != nil {
			return nil, nil, err
		}
		var versions map[string]string
		if err := json.Unmarshal([]byte(seal.SourceVersions), &versions); err != nil {
			return nil, nil, err
		}
		for id := range versions {
			sources[id] = true
		}
		out = append(out, page)
		if len(out) >= 200 {
			break
		}
	}
	ids := make([]string, 0, len(sources))
	for id := range sources {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return out, types.StringArray(ids), nil
}

func retireAssetWikiRepairReceipt(tx *gorm.DB, page *types.WikiPage, state string) error {
	key := wikiDigest([]any{page.ID, page.Version, page.BodyDependencyETag()})
	return tx.Table("task_pending_ops").Where("tenant_id=? AND scope='wiki_asset_repair' AND scope_id=? AND "+
		"dedup_key=? AND op='repair'", page.TenantID, page.KnowledgeBaseID, key).Update("op", state).Error
}
