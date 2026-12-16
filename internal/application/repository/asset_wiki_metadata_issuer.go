package repository

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type (
	wikiFreshMetadataKey    struct{}
	wikiFreshMetadataOutput struct{ Page, Output, Inputs string }
)

func wikiFreshMetadataOutputDigest(page *types.WikiPage) string {
	return wikiDigest([]any{
		page.KnowledgeBaseID, page.Slug, page.PageType, page.Title, page.Content, page.Summary,
		page.Aliases, page.SourceRefs, page.ChunkRefs, page.PageMetadata,
	})
}

// WithParsedWikiAssetReconstruction is called ONLY after the server's actual
// source-only output protocol parsed successfully (or its verified index
// producer completed). It cannot be supplied by HTTP/model JSON. The private
// generation proof, trace, exact target and output are independently required;
// a previous valid page seal/FreshFromVerifiedSource boolean cannot mint it.
func WithParsedWikiAssetReconstruction(
	ctx context.Context, page *types.WikiPage, output WikiAssetReconstructionOutput,
) (context.Context, error) {
	p, _ := ctx.Value(wikiGenerationProofKey{}).(*wikiGenerationProof)
	s := preservingGeneration(ctx)
	if !output.matches(page) || p == nil || s == nil {
		return ctx, ErrWikiMCPUnverified
	}
	s.mu.Lock()
	target, ok := s.refresh[page.Slug]
	snapshot := s.assetRepairs[target.PageID]
	s.mu.Unlock()
	if !ok || !target.AssetReconstruction || !target.FreshFromVerifiedSource || snapshot == "" ||
		page.ID != target.PageID || page.KnowledgeBaseID != p.KB || page.TenantID != p.Tenant ||
		page.Title == "" || page.Content == "" {
		return ctx, ErrWikiMCPUnverified
	}
	trace := SnapshotWikiInputTrace(ctx)
	if trace == nil || trace.proof != p || trace.broad {
		return ctx, ErrWikiMCPUnverified
	}
	traced := tracedWikiSources(ctx, p)
	for _, ref := range page.SourceRefs {
		id := types.WikiSourceKnowledgeID(ref)
		if id == "" || p.Sources[id] == "" || traced[id] != p.Sources[id] {
			return ctx, ErrWikiMCPUnverified
		}
	}
	if len(traced) == 0 || page.PageType != types.WikiPageTypeIndex &&
		wikiDigest(assetWikiContributorIDs(page.SourceRefs)) != wikiDigest(target.Sources) {
		return ctx, ErrWikiMCPUnverified
	}
	return context.WithValue(ctx, wikiFreshMetadataKey{}, wikiFreshMetadataOutput{
		Page: page.ID, Output: wikiFreshMetadataOutputDigest(page), Inputs: wikiDigest(traced),
	}), nil
}

func issueWikiAssetMetadata(ctx context.Context, tx *gorm.DB, page *types.WikiPage) error {
	if !types.AssetLifecycleGuardsEnabled(tx) {
		return nil
	}
	capability, has := ctx.Value(wikiFreshMetadataKey{}).(wikiFreshMetadataOutput)
	affected, err := types.WikiAssetMetadataAffected(tx, page)
	if err != nil {
		return err
	}
	if !has {
		if affected {
			return types.ErrAssetNotVisible
		}
		return nil
	}
	p, _ := ctx.Value(wikiGenerationProofKey{}).(*wikiGenerationProof)
	if p == nil || capability.Page != page.ID || capability.Output != wikiFreshMetadataOutputDigest(page) ||
		capability.Inputs != wikiDigest(tracedWikiSources(ctx, p)) {
		return ErrWikiMCPUnverified
	}
	ready, err := types.WikiAssetMetadataSQLReady(tx)
	if err != nil {
		return err
	}
	if !ready {
		return ErrWikiMCPUnverified
	}
	// Re-run independent current navigation/source evidence after the saved
	// fields and normal seal are final, while the existing write locks remain.
	sources := assetWikiContributorIDs(page.SourceRefs)
	if _, err := assetWikiRepairNavigation(tx, page, sources); err != nil {
		return err
	}
	var seal WikiMCPProvenance
	if err := tx.Where("page_id=? AND tenant_id=? AND knowledge_base_id=?", page.ID, page.TenantID,
		page.KnowledgeBaseID).Take(&seal).Error; err != nil {
		return err
	}
	if err := verifyWikiSeal(page, p, &seal, nil, true); err != nil {
		return err
	}
	var versions map[string]string
	if err := json.Unmarshal([]byte(seal.SourceVersions), &versions); err != nil {
		return err
	}
	if wikiDigest(versions) != capability.Inputs {
		return ErrWikiMCPUnverified
	}
	goDigest, err := types.WikiAssetMetadataGoDigest(page)
	if err != nil {
		return err
	}
	rowDigest, err := wikiAssetMetadataRowDigest(tx, "page", page.ID, page.TenantID, page.KnowledgeBaseID)
	if err != nil {
		return err
	}
	immutable, err := wikiAssetMetadataImmutableDigest(tx, page)
	if err != nil {
		return err
	}
	epochs, err := wikiAssetMetadataEpochs(tx, page, versions)
	if err != nil {
		return err
	}
	navigation, err := wikiAssetMetadataNavigation(tx, page)
	if err != nil {
		return err
	}
	holds, err := assetWikiHolds(tx, page)
	if err != nil {
		return err
	}
	identities := make([]any, 0, len(holds))
	for _, hold := range holds {
		identities = append(identities, []any{hold.TrashRecordID, hold.KnowledgeID, hold.PageVersion})
	}
	receipt := types.WikiAssetMetadataReceipt{
		Protocol: types.WikiAssetMetadataProtocol,
		Tenant:   strconv.FormatUint(page.TenantID, 10), KB: page.KnowledgeBaseID, Page: page.ID, Version: page.Version,
		RowSHA256: rowDigest, GoSHA256: goDigest, SealSHA256: seal.PageSHA256, DependencySHA256: seal.DependencySHA256,
		SourceVersions: versions, SourceEpochs: epochs, Navigation: navigation, HoldSHA256: wikiDigest(identities),
		InputSHA256:     capability.Inputs,
		ImmutableSHA256: immutable,
	}
	return insertWikiAssetMetadataReceipt(tx, receipt)
}

func wikiAssetMetadataImmutableDigest(tx *gorm.DB, page *types.WikiPage) (string, error) {
	expression, err := types.WikiAssetMetadataImmutableDigestSQL("metadata_row")
	if err != nil {
		return "", err
	}
	var digest string
	err = tx.Raw("SELECT "+expression+" FROM wiki_pages metadata_row WHERE id=? AND tenant_id=? "+
		"AND knowledge_base_id=? AND deleted_at IS NULL", page.ID, page.TenantID,
		page.KnowledgeBaseID).Row().Scan(&digest)
	return digest, err
}

func wikiAssetMetadataRowDigest(tx *gorm.DB, kind, id string, tenant uint64, kb string) (string, error) {
	expression, err := types.WikiAssetMetadataNavigationDigestSQL(kind, "metadata_row")
	if err != nil {
		return "", err
	}
	table := "wiki_pages"
	if kind == "folder" {
		table = "wiki_folders"
	}
	var digest string
	err = tx.Raw("SELECT "+expression+" FROM "+table+" metadata_row WHERE id=? AND tenant_id=? "+
		"AND knowledge_base_id=? AND deleted_at IS NULL", id, tenant, kb).Row().Scan(&digest)
	return digest, err
}

func wikiAssetMetadataEpochs(tx *gorm.DB, page *types.WikiPage, versions map[string]string) (map[string][4]string, error) {
	ids := make([]string, 0, len(versions))
	for id := range versions {
		ids = append(ids, id)
	}
	if len(ids) == 0 || len(ids) > 2048 {
		return nil, ErrWikiMCPUnverified
	}
	if err := checkDocumentEpochCoverage(tx); err != nil {
		return nil, err
	}
	var rows []struct {
		ID, KB, Incarnation string
		Tenant              uint64
		Generation          int64
	}
	if err := tx.Raw(`SELECT k.id,k.tenant_id AS tenant,k.knowledge_base_id AS kb,e.generation,e.incarnation
 FROM knowledges k JOIN document_access_epochs e ON e.knowledge_id=k.id
 WHERE k.id IN ? AND k.tenant_id=? AND k.knowledge_base_id=? AND k.deleted_at IS NULL
 ORDER BY k.id`, ids, page.TenantID, page.KnowledgeBaseID).Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) != len(ids) {
		return nil, ErrWikiMCPInputsChanged
	}
	out := map[string][4]string{}
	for _, r := range rows {
		if r.Generation < 1 || len(r.Incarnation) != 32 {
			return nil, ErrWikiMCPInputsChanged
		}
		out[r.ID] = [4]string{strconv.FormatUint(r.Tenant, 10), r.KB, strconv.FormatInt(r.Generation, 10), r.Incarnation}
	}
	return out, nil
}

func wikiAssetMetadataNavigation(tx *gorm.DB, page *types.WikiPage) ([]types.WikiAssetMetadataNavigation, error) {
	out := []types.WikiAssetMetadataNavigation{}
	seen := map[string]bool{}
	for id := page.FolderID; id != ""; {
		if seen[id] || len(out) >= 63 {
			return nil, ErrWikiMCPUnverified
		}
		seen[id] = true
		var folder types.WikiFolder
		if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Where("id=? AND tenant_id=? AND knowledge_base_id=?",
			id, page.TenantID, page.KnowledgeBaseID).Take(&folder).Error; err != nil {
			return nil, err
		}
		digest, err := wikiAssetMetadataRowDigest(tx, "folder", id, page.TenantID, page.KnowledgeBaseID)
		if err != nil {
			return nil, err
		}
		out = append(out, types.WikiAssetMetadataNavigation{Kind: "folder", ID: id, SHA256: digest})
		id = folder.ParentID
	}
	if page.ParentSlug != "" {
		var parent types.WikiPage
		if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Where("slug=? AND tenant_id=? AND knowledge_base_id=?",
			page.ParentSlug, page.TenantID, page.KnowledgeBaseID).Take(&parent).Error; err != nil {
			return nil, err
		}
		expression, err := types.WikiAssetMetadataParentDigestSQL("metadata_parent")
		if err != nil {
			return nil, err
		}
		var digest string
		if err := tx.Raw("SELECT "+expression+" FROM wiki_pages metadata_parent WHERE id=? AND tenant_id=? "+
			"AND knowledge_base_id=? AND deleted_at IS NULL", parent.ID, page.TenantID,
			page.KnowledgeBaseID).Row().Scan(&digest); err != nil {
			return nil, err
		}
		out = append(out, types.WikiAssetMetadataNavigation{Kind: "page", ID: parent.ID, SHA256: digest})
	}
	return out, nil
}

// Called only inside the existing locked publication transaction. Generic
// queue APIs reject this scope; exact idempotence is insert-only. No claim is
// made against privileged direct SQL deleting or forging ledger records.
func insertWikiAssetMetadataReceipt(tx *gorm.DB, receipt types.WikiAssetMetadataReceipt) error {
	payload, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	if _, err := types.ParseWikiAssetMetadataReceipt(payload); err != nil {
		return err
	}
	canonical, key, err := types.CanonicalWikiAssetMetadataPayload(tx, payload)
	if err != nil {
		return err
	}
	var existing []types.TaskPendingOp
	if err := tx.Where("tenant_id=? AND scope=? AND scope_id=? AND (dedup_key=? OR "+
		"(payload->>'page_id'=? AND payload->>'version'=? AND payload->>'row_sha256'=?))", receipt.Tenant,
		types.WikiAssetMetadataAttestationScope, receipt.KB, key, receipt.Page, strconv.Itoa(receipt.Version),
		receipt.RowSHA256).Limit(2).Find(&existing).Error; err != nil {
		return err
	}
	if len(existing) > 0 {
		if len(existing) != 1 || string(existing[0].Payload) != canonical || existing[0].Op != "attested" ||
			existing[0].TaskType != "wiki:metadata_attestation" || existing[0].FailCount != 0 || existing[0].ClaimedAt != nil {
			return ErrWikiMCPInputsChanged
		}
		return nil
	}
	tenant, err := strconv.ParseUint(receipt.Tenant, 10, 64)
	if err != nil {
		return err
	}
	return tx.Create(&types.TaskPendingOp{
		TenantID: tenant, TaskType: "wiki:metadata_attestation",
		Scope: types.WikiAssetMetadataAttestationScope, ScopeID: receipt.KB, DedupKey: key, Op: "attested",
		Payload: json.RawMessage(canonical), EnqueuedAt: time.Now().UTC(),
	}).Error
}
