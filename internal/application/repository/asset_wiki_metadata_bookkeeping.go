package repository

import (
	"encoding/json"
	"sort"
	"strconv"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type wikiMetadataBookkeeping struct {
	before           types.WikiPage
	receipt          *types.WikiAssetMetadataReceipt
	key              string
	seal             WikiMCPProvenance
	authoritySources map[string]bool
	authorityDigest  string
}

type wikiMetadataBookkeepingKey struct{}

func readWikiMetadataBookkeepingOutput(tx *gorm.DB, state *wikiMetadataBookkeeping, saved *types.WikiPage) error {
	// The old exact-row receipt cannot authorize just-written bookkeeping
	// bytes. This private locked output is used only for sealing/receipt issuance;
	// the ordinary guarded reload still runs before commit and any return.
	err := tx.Raw("SELECT * FROM wiki_pages WHERE id=? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL",
		state.before.ID, state.before.TenantID, state.before.KnowledgeBaseID).Scan(saved).Error
	if err != nil {
		return err
	}
	if saved.ID == "" {
		return ErrWikiPageConflict
	}
	return nil
}

// The first row/receipt/endpoint reads determine a bounded lock set ONLY.
// None of these pre-reads grants authority. Source/endpoint drift aborts after
// locks; this function never discovers and acquires additional locks later.
func beginWikiMetadataBookkeeping(tx *gorm.DB, proposed *types.WikiPage, mutatesBody bool) (*wikiMetadataBookkeeping, error) {
	if !types.AssetLifecycleGuardsEnabled(tx) || tx.Name() != "postgres" {
		return nil, nil
	}
	var before types.WikiPage
	if err := tx.Raw("SELECT * FROM wiki_pages WHERE id=? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL",
		proposed.ID, proposed.TenantID, proposed.KnowledgeBaseID).Scan(&before).Error; err != nil {
		return nil, err
	}
	if before.ID == "" {
		return nil, ErrWikiPageConflict
	}
	affected, err := types.WikiAssetMetadataAffected(tx, &before)
	if err != nil || !affected {
		return nil, err
	}
	if mutatesBody {
		return nil, types.ErrAssetNotVisible
	}
	goHash, err := types.WikiAssetMetadataGoDigest(&before)
	if err != nil {
		return nil, err
	}
	var ops []types.TaskPendingOp
	if err := tx.Where("tenant_id=? AND scope=? AND scope_id=? AND payload->>'page_id'=? "+
		"AND payload->>'version'=? AND payload->>'go_sha256'=?", before.TenantID,
		types.WikiAssetMetadataAttestationScope, before.KnowledgeBaseID, before.ID,
		strconv.Itoa(before.Version), goHash).Limit(2).Find(&ops).Error; err != nil {
		return nil, err
	}
	if len(ops) != 1 {
		return nil, types.ErrAssetNotVisible
	}
	receipt, err := types.ParseWikiAssetMetadataReceipt(ops[0].Payload)
	if err != nil {
		return nil, err
	}
	if receipt.TransferDepth >= types.WikiAssetMetadataMaxTransfers {
		return nil, types.ErrAssetNotVisible
	}
	known := map[string]bool{}
	for _, slug := range append(append([]string(nil), before.InLinks...), before.OutLinks...) {
		known[slug] = true
	}
	added := map[string]bool{}
	for _, slug := range append(append([]string(nil), proposed.InLinks...), proposed.OutLinks...) {
		if slug == "" || len(slug) > 255 {
			return nil, ErrWikiMCPUnverified
		}
		if !known[slug] {
			added[slug] = true
		}
	}
	if len(added) > wikiInteractiveEndpointLimit {
		return nil, &types.WikiMetadataReadBudgetError{}
	}
	slugs := make([]string, 0, len(added))
	for slug := range added {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)
	type endpoint struct {
		ID, Slug, Versions string
		Bytes              int64
	}
	var endpoints []endpoint
	if len(slugs) > 0 {
		if err := tx.Raw(`SELECT p.id,p.slug,s.source_versions AS versions,
 octet_length(to_jsonb(p)::text) AS bytes FROM wiki_pages p JOIN wiki_mcp_provenance s
 ON s.page_id=p.id AND s.tenant_id=p.tenant_id AND s.knowledge_base_id=p.knowledge_base_id
 WHERE p.tenant_id=? AND p.knowledge_base_id=? AND p.slug IN ? AND p.deleted_at IS NULL
 AND p.status<>'archived' AND octet_length(s.source_versions)<=262144 ORDER BY p.id`,
			before.TenantID, before.KnowledgeBaseID, slugs).Scan(&endpoints).Error; err != nil {
			return nil, err
		}
		if len(endpoints) != len(slugs) {
			return nil, ErrWikiPageConflict
		}
	}
	set := map[string]bool{}
	for id := range receipt.SourceVersions {
		set[id] = true
	}
	pageIDs := []string{before.ID}
	var bytes int64
	for _, endpoint := range endpoints {
		bytes += endpoint.Bytes + int64(len(endpoint.Versions))
		if bytes > 16<<20 {
			return nil, &types.WikiMetadataReadBudgetError{}
		}
		var versions map[string]string
		if json.Unmarshal([]byte(endpoint.Versions), &versions) != nil || len(versions) == 0 {
			return nil, ErrWikiMCPUnverified
		}
		for id := range versions {
			set[id] = true
		}
		pageIDs = append(pageIDs, endpoint.ID)
	}
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if err := lockWikiAssetAuthority(tx, before.TenantID, before.KnowledgeBaseID, ids); err != nil {
		return nil, err
	}
	sort.Strings(pageIDs)
	var locked []string
	if err := tx.Table("wiki_pages").Select("id").Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id IN ? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL", pageIDs,
			before.TenantID, before.KnowledgeBaseID).Order("id").Find(&locked).Error; err != nil {
		return nil, err
	}
	if len(locked) != len(pageIDs) {
		return nil, ErrWikiPageConflict
	}
	// Lock discovery sizes were untrusted too. Recheck every endpoint's
	// allocation bound under the acquired page locks BEFORE hydrating bodies.
	var lockedBytes int64
	if len(slugs) > 0 {
		if err := tx.Raw(`SELECT COALESCE(sum(octet_length(to_jsonb(p)::text)),0)
 FROM wiki_pages p WHERE p.tenant_id=? AND p.knowledge_base_id=? AND p.id IN ?`,
			before.TenantID, before.KnowledgeBaseID, pageIDs).Row().Scan(&lockedBytes); err != nil {
			return nil, err
		}
		if lockedBytes > 16<<20 {
			return nil, &types.WikiMetadataReadBudgetError{}
		}
	}
	physical, err := wikiAssetMetadataRowDigest(tx, "page", before.ID, before.TenantID, before.KnowledgeBaseID)
	if err != nil {
		return nil, err
	}
	if physical != receipt.RowSHA256 {
		return nil, ErrWikiPageConflict
	}
	if err := types.CheckWikiAssetMetadataAttestation(tx, &before); err != nil {
		return nil, err
	}
	state := &wikiMetadataBookkeeping{before: before, receipt: receipt, key: ops[0].DedupKey}
	if err := tx.Where("page_id=? AND tenant_id=? AND knowledge_base_id=?", before.ID, before.TenantID,
		before.KnowledgeBaseID).Take(&state.seal).Error; err != nil {
		return nil, err
	}
	if err := verifyWikiSeal(&before, nil, &state.seal, nil, false); err != nil {
		return nil, err
	}
	var currentVersions map[string]string
	if json.Unmarshal([]byte(state.seal.SourceVersions), &currentVersions) != nil ||
		wikiDigest(currentVersions) != wikiDigest(receipt.SourceVersions) {
		return nil, ErrWikiMCPInputsChanged
	}
	proof, err := wikiDependenciesSelected(tx, before.KnowledgeBaseID, nil, set)
	if err != nil {
		return nil, err
	}
	if err := verifyWikiProof(tx, &before, proof, false, nil); err != nil {
		return nil, err
	}
	state.authoritySources = set
	state.authorityDigest = wikiDigest([]any{proof.Sources, proof.Epochs})
	for _, expected := range endpoints {
		var current types.WikiPage
		if err := tx.Where("id=? AND tenant_id=? AND knowledge_base_id=?", expected.ID, before.TenantID,
			before.KnowledgeBaseID).Take(&current).Error; err != nil {
			return nil, err
		}
		var seal WikiMCPProvenance
		if err := tx.Where("page_id=? AND tenant_id=? AND knowledge_base_id=?", current.ID, current.TenantID,
			current.KnowledgeBaseID).Take(&seal).Error; err != nil {
			return nil, err
		}
		if current.Slug != expected.Slug || seal.SourceVersions != expected.Versions {
			return nil, ErrWikiMCPInputsChanged
		}
		var versions map[string]string
		if json.Unmarshal([]byte(seal.SourceVersions), &versions) != nil {
			return nil, ErrWikiMCPUnverified
		}
		for id := range versions {
			if !set[id] {
				return nil, ErrWikiMCPInputsChanged
			}
		}
		if err := verifyWikiProof(tx, &current, proof, false, nil); err != nil {
			return nil, err
		}
	}
	return state, nil
}

func wikiSourceVersionIDs(versions map[string]string) []string {
	ids := make([]string, 0, len(versions))
	for id := range versions {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func finishWikiMetadataBookkeeping(tx *gorm.DB, state *wikiMetadataBookkeeping, saved *types.WikiPage) error {
	if state == nil {
		return nil
	}
	if saved.ID != state.before.ID || saved.Version != state.before.Version ||
		(saved.Status != state.before.Status && !(state.before.Status == types.WikiPageStatusDraft &&
			saved.Status == types.WikiPageStatusPublished)) || saved.UpdatedAt.Before(state.before.UpdatedAt) {
		return types.ErrAssetNotVisible
	}
	immutable, err := wikiAssetMetadataImmutableDigest(tx, saved)
	if err != nil {
		return err
	}
	if immutable != state.receipt.ImmutableSHA256 {
		return types.ErrAssetNotVisible
	}
	current, err := wikiDependenciesSelected(tx, saved.KnowledgeBaseID, nil, state.authoritySources)
	if err != nil {
		return err
	}
	if wikiDigest([]any{current.Sources, current.Epochs}) != state.authorityDigest {
		return ErrWikiMCPInputsChanged
	}
	epochs, err := wikiAssetMetadataEpochs(tx, saved, state.receipt.SourceVersions)
	if err != nil {
		return err
	}
	nav, err := wikiAssetMetadataNavigation(tx, saved)
	if err != nil {
		return err
	}
	if wikiDigest(epochs) != wikiDigest(state.receipt.SourceEpochs) ||
		wikiDigest(nav) != wikiDigest(state.receipt.Navigation) {
		return ErrWikiMCPInputsChanged
	}
	// No body/title/alias/source input changed. Retain the independently valid
	// original complete source closure rather than broadening it to a batch's
	// unrelated C input. Only the authorized bookkeeping output digest changes.
	seal := state.seal
	seal.PageSHA256 = wikiPageDigest(saved)
	if err := tx.Model(&WikiMCPProvenance{}).Where("page_id=? AND tenant_id=? AND knowledge_base_id=?",
		saved.ID, saved.TenantID, saved.KnowledgeBaseID).Updates(map[string]any{
		"page_sha256": seal.PageSHA256, "dependency_sha256": seal.DependencySHA256,
		"source_versions": seal.SourceVersions,
	}).Error; err != nil {
		return err
	}
	r := *state.receipt
	r.PreviousReceipt = state.key
	r.TransferDepth++
	if r.OriginReceipt == "" {
		r.OriginReceipt = state.key
	}
	r.RowSHA256, err = wikiAssetMetadataRowDigest(tx, "page", saved.ID, saved.TenantID, saved.KnowledgeBaseID)
	if err != nil {
		return err
	}
	r.GoSHA256, err = types.WikiAssetMetadataGoDigest(saved)
	if err != nil {
		return err
	}
	r.SealSHA256 = seal.PageSHA256
	r.DependencySHA256 = seal.DependencySHA256
	return insertWikiAssetMetadataReceipt(tx, r)
}
