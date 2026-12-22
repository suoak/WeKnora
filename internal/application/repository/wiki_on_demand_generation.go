package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	wikiOnDemandSlugChunkSize       = 200
	wikiOnDemandSourceRefLimit      = 2000
	wikiOnDemandSimilarCandidateCap = 200
	wikiOnDemandRecentCandidateCap  = 400
	wikiOnDemandFolderPageLimit     = 200
)

// wikiGenerationEagerPageLimit defaults to wikiMCPMaxPages (20000) and can
// only be lowered in tests; production never raises or removes the 20000 cap.
var wikiGenerationEagerPageLimit atomic.Int64

func init() {
	wikiGenerationEagerPageLimit.Store(wikiMCPMaxPages)
}

func wikiGenerationEagerLimit() int {
	limit := int(wikiGenerationEagerPageLimit.Load())
	if limit < 1 || limit > wikiMCPMaxPages {
		return wikiMCPMaxPages
	}
	return limit
}

// SetWikiGenerationEagerPageLimitForTest lowers the eager page-scan threshold
// in tests so over-cap on-demand verification can be exercised deterministically.
// It refuses values outside [1, wikiMCPMaxPages] and never raises the safety cap.
func SetWikiGenerationEagerPageLimitForTest(limit int) func() {
	if limit < 1 || limit > wikiMCPMaxPages {
		panic("wiki generation eager page limit must be within [1, 20000]")
	}
	prev := wikiGenerationEagerPageLimit.Swap(int64(limit))
	return func() {
		wikiGenerationEagerPageLimit.Store(prev)
	}
}

func onDemandGeneration(ctx context.Context) (*wikiGenerationProof, *wikiPreservingGeneration) {
	if ctx == nil {
		return nil, nil
	}
	proof, _ := ctx.Value(wikiGenerationProofKey{}).(*wikiGenerationProof)
	if proof == nil || proof.Replacement == nil || !proof.Replacement.onDemand {
		return nil, nil
	}
	return proof, proof.Replacement
}

func (p *wikiPreservingGeneration) markReadable(pageID string) {
	if p == nil || pageID == "" {
		return
	}
	p.mu.Lock()
	if p.readable == nil {
		p.readable = make(map[string]bool)
	}
	p.readable[pageID] = true
	p.mu.Unlock()
}

func (p *wikiPreservingGeneration) recordStaleIfUnset(page *types.WikiPage) {
	if p == nil || page == nil || page.Slug == "" {
		return
	}
	digest := wikiDigest(page)
	p.mu.Lock()
	if p.stale == nil {
		p.stale = make(map[string]string)
	}
	if p.stale[page.Slug] == "" {
		p.stale[page.Slug] = digest
	}
	p.mu.Unlock()
}

func (p *wikiPreservingGeneration) hasAssetRepair(pageID string) bool {
	if p == nil || pageID == "" {
		return false
	}
	p.mu.Lock()
	held := p.assetRepairs[pageID] != ""
	p.mu.Unlock()
	return held
}

func checkOnDemandEpoch(db *gorm.DB, proof *wikiGenerationProof) error {
	if proof == nil {
		return ErrWikiMCPUnverified
	}
	proof.mu.Lock()
	expectedGen, expectedInc := proof.WikiGeneration, proof.WikiIncarnation
	kb := proof.KB
	proof.mu.Unlock()
	if err := checkWikiMCPEpochCoverage(db); err != nil {
		return err
	}
	current, err := readWikiMCPEpoch(db, kb)
	if err != nil {
		return err
	}
	if current.Generation != expectedGen || current.Incarnation != expectedInc {
		return ErrWikiMCPInputsChanged
	}
	return nil
}

func checkOnDemandReadBoundary(
	ctx context.Context, db *gorm.DB, proof *wikiGenerationProof, state *wikiPreservingGeneration, kb string,
) error {
	if proof == nil || state == nil || kb == "" || kb != proof.KB || kb != state.kb || proof.Tenant != state.tenant {
		return ErrWikiMCPUnverified
	}
	verifyDB := db.WithContext(ctx).Session(&gorm.Session{NewDB: true})
	if err := checkOnDemandEpoch(verifyDB, proof); err != nil {
		return err
	}
	if err := types.CheckPrivateKBRead(verifyDB, "", kb); err != nil {
		return err
	}
	guarded, err := types.CheckWikiVerifiedRead(verifyDB, "", kb, nil)
	if err != nil {
		return err
	}
	if !guarded {
		return ErrWikiMCPUnverified
	}
	return nil
}

func verifyOnDemandSettledAssetPage(
	db *gorm.DB, page *types.WikiPage, proof *wikiGenerationProof, allowed map[string]bool,
) error {
	capture, err := newWikiSelectedCapture(db, proof)
	if err != nil {
		return err
	}
	if err := capture.verify(page, allowed); err != nil {
		return err
	}
	return capture.finish()
}

func verifyOnDemandProofWithSettled(
	verifyDB *gorm.DB, page *types.WikiPage, proof, fresh *wikiGenerationProof, allowed map[string]bool,
) error {
	err := verifyWikiProof(verifyDB, page, fresh, false, allowed)
	if err == nil {
		return nil
	}
	if errors.Is(err, types.ErrAssetNotVisible) || errors.Is(err, types.ErrLegacySourceRestricted) {
		return verifyOnDemandSettledAssetPage(verifyDB, page, proof, allowed)
	}
	return err
}

func traceVerifiedOnDemandPage(ctx context.Context, seal *WikiMCPProvenance, proof *wikiGenerationProof) error {
	t, _ := ctx.Value(wikiInputTraceKey{}).(*WikiInputTrace)
	if t == nil || t.proof != proof {
		return nil
	}
	if seal == nil {
		return ErrWikiMCPUnverified
	}
	if isWikiManualSeal(seal) {
		BroadenWikiInputTrace(ctx)
		return nil
	}
	var sources map[string]string
	if err := json.Unmarshal([]byte(seal.SourceVersions), &sources); err != nil || len(sources) == 0 {
		return ErrWikiMCPUnverified
	}
	t.mu.Lock()
	for id := range sources {
		t.ids[id] = true
	}
	t.mu.Unlock()
	return nil
}

func hasUnresolvedAssetHold(db *gorm.DB, page *types.WikiPage) (bool, error) {
	if !types.AssetLifecycleGuardsEnabled(db) {
		return false, nil
	}
	var count int64
	if err := db.Raw(
		`SELECT COUNT(*) FROM knowledge_asset_wiki_holds WHERE tenant_id=? AND page_id=? AND resolved_at IS NULL`,
		page.TenantID, page.ID,
	).Scan(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

func isOnDemandExclusionError(err error) bool {
	return errors.Is(err, ErrWikiMCPUnverified) ||
		errors.Is(err, types.ErrAssetNotVisible) ||
		errors.Is(err, types.ErrLegacySourceRestricted)
}

// verifyOnDemandCandidate synchronously proves one candidate WikiPage against
// the current generation proof, live source closure, asset holds, and prompt
// isolation rules. Unverified/stale/held/excluded rows return (false, nil) and
// never leak to the caller; concurrent input/epoch drift and DB errors fail closed.
func verifyOnDemandCandidate(
	ctx context.Context,
	db *gorm.DB,
	proof *wikiGenerationProof,
	state *wikiPreservingGeneration,
	page *types.WikiPage,
	recordStale bool,
	recordTrace bool,
	honorMapNarrowing bool,
) (bool, error) {
	if page == nil || page.ID == "" || page.DeletedAt.Valid ||
		page.TenantID != proof.Tenant || page.KnowledgeBaseID != proof.KB {
		return false, nil
	}
	verifyDB := db.WithContext(ctx).Session(&gorm.Session{NewDB: true})
	if state.hasAssetRepair(page.ID) {
		return false, nil
	}
	held, err := hasUnresolvedAssetHold(verifyDB, page)
	if err != nil {
		return false, err
	}
	if held {
		return false, nil
	}
	var seal WikiMCPProvenance
	if err := verifyDB.Where(
		"page_id=? AND tenant_id=? AND knowledge_base_id=?",
		page.ID, proof.Tenant, proof.KB,
	).Take(&seal).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if recordStale {
				state.recordStaleIfUnset(page)
			}
			return false, nil
		}
		return false, err
	}
	sourceIDs := state.eligible
	if !isWikiManualSeal(&seal) {
		if WikiBoundedSourceRecoveryActive(ctx) {
			var versions map[string]string
			if json.Unmarshal([]byte(seal.SourceVersions), &versions) != nil {
				return false, ErrWikiMCPUnverified
			}
			for id := range versions {
				if !state.eligible[id] {
					return false, nil
				}
			}
		}
		if err := verifyWikiSeal(page, proof, &seal, state.eligible, true); err != nil {
			if isOnDemandExclusionError(err) {
				if recordStale {
					state.recordStaleIfUnset(page)
				}
				return false, nil
			}
			return false, err
		}
		var sources map[string]string
		if json.Unmarshal([]byte(seal.SourceVersions), &sources) != nil || len(sources) == 0 || len(sources) > 2048 {
			if recordStale {
				state.recordStaleIfUnset(page)
			}
			return false, nil
		}
		sourceIDs = make(map[string]bool, len(sources))
		for id := range sources {
			sourceIDs[id] = true
		}
	}
	fresh, err := wikiDependenciesSelected(verifyDB, proof.KB, nil, sourceIDs, proof)
	if err != nil {
		return false, err
	}
	for id := range sourceIDs {
		if fresh.Sources[id] != proof.Sources[id] || fresh.Epochs[id] != proof.Epochs[id] {
			return false, ErrWikiMCPInputsChanged
		}
	}
	if err := verifyOnDemandProofWithSettled(verifyDB, page, proof, fresh, nil); err != nil {
		if isOnDemandExclusionError(err) {
			if recordStale {
				state.recordStaleIfUnset(page)
			}
			return false, nil
		}
		return false, err
	}
	if state.modelInputs != nil {
		if honorMapNarrowing && wikiMapInputOnly(ctx) {
			if err := verifyOnDemandProofWithSettled(verifyDB, page, proof, fresh, state.modelInputs); err != nil {
				if isOnDemandExclusionError(err) {
					return false, nil
				}
				return false, err
			}
		}
		if promptInputs := wikiPromptPageSources(page, state.modelInputs); promptInputs != nil {
			if err := verifyOnDemandProofWithSettled(verifyDB, page, proof, fresh, promptInputs); err != nil {
				if isOnDemandExclusionError(err) {
					if recordStale {
						state.recordStaleIfUnset(page)
					}
					return false, nil
				}
				return false, err
			}
		}
	}
	if recordTrace {
		if err := traceVerifiedOnDemandPage(ctx, &seal, proof); err != nil {
			return false, err
		}
		page.ReadETag = page.DependencyETag()
		page.ReadBodyETag = page.BodyDependencyETag()
		state.markReadable(page.ID)
	}
	return true, nil
}

// verifyOnDemandReplaceTarget ensures Create never silently overwrites a valid
// verified page or an uncaptured held page when on-demand candidate reads did
// not previously observe the slug.
func verifyOnDemandReplaceTarget(
	ctx context.Context,
	tx *gorm.DB,
	previous *types.WikiPage,
	proof *wikiGenerationProof,
	state *wikiPreservingGeneration,
) error {
	if proof == nil || state == nil || previous == nil ||
		previous.TenantID != proof.Tenant || previous.KnowledgeBaseID != proof.KB {
		return ErrWikiMCPUnverified
	}
	held, err := hasUnresolvedAssetHold(tx, previous)
	if err != nil {
		return err
	}
	if held && !state.hasAssetRepair(previous.ID) {
		return ErrWikiPageConflict
	}
	if WikiBoundedSourceRecoveryActive(ctx) {
		var seal WikiMCPProvenance
		err := tx.Where("tenant_id=? AND knowledge_base_id=? AND page_id=?", proof.Tenant, proof.KB, previous.ID).
			Take(&seal).
			Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err == nil && !isWikiManualSeal(&seal) {
			var versions map[string]string
			if json.Unmarshal([]byte(seal.SourceVersions), &versions) != nil {
				return ErrWikiMCPUnverified
			}
			for id := range versions {
				if !state.eligible[id] {
					return ErrWikiMCPUnverified
				}
			}
		}
	}
	// Evaluate Reduce-level readability (not Map-only narrowing) so a valid
	// shared page can never be misclassified as stale during Create.
	admitted, err := verifyOnDemandCandidate(ctx, tx, proof, state, previous, false, false, false)
	if err != nil {
		return err
	}
	if admitted {
		return ErrWikiPageConflict
	}
	return nil
}

func onDemandCandidateBaseQuery(db *gorm.DB, proof *wikiGenerationProof, alias string) *gorm.DB {
	q := db.Session(&gorm.Session{NewDB: true, SkipHooks: true}).
		Table("wiki_pages AS "+alias).
		Where(alias+".tenant_id = ? AND "+alias+".knowledge_base_id = ? AND "+alias+".deleted_at IS NULL",
			proof.Tenant, proof.KB).
		Where(fmt.Sprintf(
			`EXISTS (SELECT 1 FROM wiki_mcp_provenance %[1]sp `+
				`WHERE %[1]sp.page_id=%[1]s.id AND %[1]sp.tenant_id=%[1]s.tenant_id `+
				`AND %[1]sp.knowledge_base_id=%[1]s.knowledge_base_id)`,
			alias,
		))
	if types.AssetLifecycleGuardsEnabled(db) {
		q = q.Where(fmt.Sprintf(
			`NOT EXISTS (SELECT 1 FROM knowledge_asset_wiki_holds %[1]sh `+
				`WHERE %[1]sh.tenant_id=%[1]s.tenant_id AND %[1]sh.page_id=%[1]s.id `+
				`AND %[1]sh.resolved_at IS NULL)`,
			alias,
		))
	}
	return q
}

func wikiPageToLite(p *types.WikiPage) types.WikiPageLite {
	return types.WikiPageLite{
		Slug:     p.Slug,
		Title:    p.Title,
		PageType: p.PageType,
		Status:   p.Status,
		Aliases:  p.Aliases,
		OutLinks: p.OutLinks,
	}
}

func (r *wikiPageRepository) onDemandGetBySlug(
	ctx context.Context, proof *wikiGenerationProof, state *wikiPreservingGeneration, kbID, slug string,
) (*types.WikiPage, error) {
	if err := checkOnDemandReadBoundary(ctx, r.db, proof, state, kbID); err != nil {
		return nil, err
	}
	var pages []*types.WikiPage
	if err := r.db.WithContext(ctx).Session(&gorm.Session{NewDB: true, SkipHooks: true}).
		Raw(
			`SELECT * FROM wiki_pages WHERE tenant_id=? AND knowledge_base_id=? `+
				`AND slug=? AND deleted_at IS NULL LIMIT 1`,
			proof.Tenant, kbID, slug,
		).Scan(&pages).Error; err != nil {
		return nil, err
	}
	if len(pages) == 0 {
		return nil, ErrWikiPageNotFound
	}
	page := pages[0]
	admitted, err := verifyOnDemandCandidate(ctx, r.db, proof, state, page, true, true, true)
	if err != nil {
		return nil, err
	}
	if !admitted {
		return nil, ErrWikiPageNotFound
	}
	return page, nil
}

func (r *wikiPageRepository) onDemandGetByID(
	ctx context.Context, proof *wikiGenerationProof, state *wikiPreservingGeneration, id string,
) (*types.WikiPage, error) {
	if err := checkOnDemandReadBoundary(ctx, r.db, proof, state, proof.KB); err != nil {
		return nil, err
	}
	var pages []*types.WikiPage
	if err := r.db.WithContext(ctx).Session(&gorm.Session{NewDB: true, SkipHooks: true}).
		Raw(
			`SELECT * FROM wiki_pages WHERE id=? AND tenant_id=? AND knowledge_base_id=? `+
				`AND deleted_at IS NULL LIMIT 1`,
			id, proof.Tenant, proof.KB,
		).Scan(&pages).Error; err != nil {
		return nil, err
	}
	if len(pages) == 0 {
		return nil, ErrWikiPageNotFound
	}
	page := pages[0]
	admitted, err := verifyOnDemandCandidate(ctx, r.db, proof, state, page, true, true, true)
	if err != nil {
		return nil, err
	}
	if !admitted {
		return nil, ErrWikiPageNotFound
	}
	return page, nil
}

func (r *wikiPageRepository) onDemandListBySlugs(
	ctx context.Context, proof *wikiGenerationProof, state *wikiPreservingGeneration, kbID string, slugs []string,
) (map[string]*types.WikiPageLite, error) {
	if len(slugs) == 0 {
		return nil, nil
	}
	if len(slugs) > wikiMCPMaxPages {
		return nil, ErrWikiMCPUnverified
	}
	if err := checkOnDemandReadBoundary(ctx, r.db, proof, state, kbID); err != nil {
		return nil, err
	}
	out := make(map[string]*types.WikiPageLite, len(slugs))
	for start := 0; start < len(slugs); start += wikiOnDemandSlugChunkSize {
		end := min(start+wikiOnDemandSlugChunkSize, len(slugs))
		chunk := slugs[start:end]
		var candidates []*types.WikiPage
		if err := onDemandCandidateBaseQuery(r.db.WithContext(ctx), proof, "od_slug").
			Select("od_slug.*").
			Where("od_slug.slug IN ?", chunk).
			Order("od_slug.id ASC").
			Limit(wikiOnDemandSlugChunkSize + 1).
			Find(&candidates).Error; err != nil {
			return nil, err
		}
		if len(candidates) > wikiOnDemandSlugChunkSize {
			return nil, ErrWikiMCPUnverified
		}
		for _, page := range candidates {
			admitted, err := verifyOnDemandCandidate(ctx, r.db, proof, state, page, false, true, true)
			if err != nil {
				return nil, err
			}
			if !admitted {
				continue
			}
			lite := wikiPageToLite(page)
			out[lite.Slug] = &lite
		}
	}
	return out, nil
}

func (r *wikiPageRepository) onDemandExistsSlugs(
	ctx context.Context, proof *wikiGenerationProof, state *wikiPreservingGeneration, kbID string, slugs []string,
) (map[string]bool, error) {
	if len(slugs) == 0 {
		return nil, nil
	}
	if len(slugs) > wikiMCPMaxPages {
		return nil, ErrWikiMCPUnverified
	}
	if err := checkOnDemandReadBoundary(ctx, r.db, proof, state, kbID); err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(slugs))
	for _, s := range slugs {
		out[s] = false
	}
	for start := 0; start < len(slugs); start += wikiOnDemandSlugChunkSize {
		end := min(start+wikiOnDemandSlugChunkSize, len(slugs))
		chunk := slugs[start:end]
		var candidates []*types.WikiPage
		if err := onDemandCandidateBaseQuery(r.db.WithContext(ctx), proof, "od_exist").
			Select("od_exist.*").
			Where("od_exist.slug IN ? AND od_exist.status <> ?", chunk, types.WikiPageStatusArchived).
			Order("od_exist.id ASC").
			Limit(wikiOnDemandSlugChunkSize + 1).
			Find(&candidates).Error; err != nil {
			return nil, err
		}
		if len(candidates) > wikiOnDemandSlugChunkSize {
			return nil, ErrWikiMCPUnverified
		}
		for _, page := range candidates {
			admitted, err := verifyOnDemandCandidate(ctx, r.db, proof, state, page, false, true, true)
			if err != nil {
				return nil, err
			}
			if admitted {
				out[page.Slug] = true
			}
		}
	}
	return out, nil
}

func onDemandSourceRefWhere(db *gorm.DB, alias, sourceKnowledgeID string) (string, []any, error) {
	needle, err := json.Marshal([]string{sourceKnowledgeID})
	if err != nil {
		return "", nil, fmt.Errorf("marshal source ref needle: %w", err)
	}
	prefix, err := json.Marshal(sourceKnowledgeID + "|")
	if err != nil {
		return "", nil, fmt.Errorf("marshal source ref prefix: %w", err)
	}
	prefixStr := string(prefix)
	if len(prefixStr) >= 2 && prefixStr[len(prefixStr)-1] == '"' {
		prefixStr = prefixStr[:len(prefixStr)-1]
	}
	likePattern := "%" + escapeLikePattern(prefixStr) + "%"
	if db.Name() == "postgres" {
		return fmt.Sprintf("(%s.source_refs @> ?::jsonb OR %s.source_refs::text LIKE ?)", alias, alias),
			[]any{string(needle), likePattern}, nil
	}
	exactQuoted, err := json.Marshal(sourceKnowledgeID)
	if err != nil {
		return "", nil, fmt.Errorf("marshal exact source ref: %w", err)
	}
	return fmt.Sprintf("(%s.source_refs LIKE ? OR %s.source_refs LIKE ?)", alias, alias),
		[]any{"%" + escapeLikePattern(string(exactQuoted)) + "%", likePattern}, nil
}

func (r *wikiPageRepository) onDemandListBySourceRef(
	ctx context.Context, proof *wikiGenerationProof, state *wikiPreservingGeneration, kbID, sourceKnowledgeID string,
) ([]*types.WikiPage, error) {
	if err := checkOnDemandReadBoundary(ctx, r.db, proof, state, kbID); err != nil {
		return nil, err
	}
	whereSQL, args, err := onDemandSourceRefWhere(r.db, "od_src", sourceKnowledgeID)
	if err != nil {
		return nil, err
	}
	var candidates []*types.WikiPage
	if err := onDemandCandidateBaseQuery(r.db.WithContext(ctx), proof, "od_src").
		Select("od_src.*").
		Where(whereSQL, args...).
		Order("od_src.id ASC").
		Limit(wikiOnDemandSourceRefLimit + 1).
		Find(&candidates).Error; err != nil {
		return nil, err
	}
	if len(candidates) > wikiOnDemandSourceRefLimit {
		return nil, ErrWikiMCPUnverified
	}
	out := make([]*types.WikiPage, 0, len(candidates))
	for _, page := range candidates {
		admitted, err := verifyOnDemandCandidate(ctx, r.db, proof, state, page, false, true, true)
		if err != nil {
			return nil, err
		}
		if admitted {
			out = append(out, page)
		}
	}
	return out, nil
}

func (r *wikiPageRepository) onDemandListSlugsBySourceRef(
	ctx context.Context, proof *wikiGenerationProof, state *wikiPreservingGeneration, kbID, sourceKnowledgeID string,
) ([]string, error) {
	pages, err := r.onDemandListBySourceRef(ctx, proof, state, kbID, sourceKnowledgeID)
	if err != nil {
		return nil, err
	}
	slugs := make([]string, 0, len(pages))
	for _, p := range pages {
		slugs = append(slugs, p.Slug)
	}
	return slugs, nil
}

func (r *wikiPageRepository) onDemandListSummariesByKnowledgeIDs(
	ctx context.Context, proof *wikiGenerationProof, state *wikiPreservingGeneration, kbID string, kids []string,
) (map[string]string, error) {
	if len(kids) == 0 {
		return nil, nil
	}
	if err := checkOnDemandReadBoundary(ctx, r.db, proof, state, kbID); err != nil {
		return nil, err
	}
	clauses := make([]string, 0, len(kids))
	args := make([]any, 0, len(kids)*2)
	kidSet := make(map[string]struct{}, len(kids))
	for _, kid := range kids {
		if kid == "" {
			continue
		}
		kidSet[kid] = struct{}{}
		sqlFrag, fragArgs, err := onDemandSourceRefWhere(r.db, "od_sum", kid)
		if err != nil {
			return nil, err
		}
		clauses = append(clauses, sqlFrag)
		args = append(args, fragArgs...)
	}
	if len(clauses) == 0 {
		return nil, nil
	}
	var candidates []*types.WikiPage
	if err := onDemandCandidateBaseQuery(r.db.WithContext(ctx), proof, "od_sum").
		Select("od_sum.*").
		Where("od_sum.page_type = ? AND od_sum.status <> ?", types.WikiPageTypeSummary, types.WikiPageStatusArchived).
		Where("("+strings.Join(clauses, " OR ")+")", args...).
		Order("od_sum.id ASC").
		Limit(wikiOnDemandSourceRefLimit + 1).
		Find(&candidates).Error; err != nil {
		return nil, err
	}
	if len(candidates) > wikiOnDemandSourceRefLimit {
		return nil, ErrWikiMCPUnverified
	}
	out := make(map[string]string, len(candidates))
	for _, page := range candidates {
		admitted, err := verifyOnDemandCandidate(ctx, r.db, proof, state, page, false, true, true)
		if err != nil {
			return nil, err
		}
		if !admitted {
			continue
		}
		for _, ref := range page.SourceRefs {
			refKID := types.WikiSourceKnowledgeID(ref)
			if _, want := kidSet[refKID]; !want {
				continue
			}
			if _, exists := out[refKID]; !exists {
				out[refKID] = page.Content
			}
		}
	}
	return out, nil
}

func (r *wikiPageRepository) onDemandFindSimilarPages(
	ctx context.Context, proof *wikiGenerationProof, state *wikiPreservingGeneration,
	kbID, query string, pageTypes []string, limit int,
) ([]*types.WikiPageLite, error) {
	if strings.TrimSpace(query) == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}
	if len(pageTypes) == 0 {
		pageTypes = []string{types.WikiPageTypeEntity, types.WikiPageTypeConcept}
	}
	if err := checkOnDemandReadBoundary(ctx, r.db, proof, state, kbID); err != nil {
		return nil, err
	}
	q := strings.ToLower(strings.TrimSpace(query))
	candidateCap := min(limit*4, wikiOnDemandSimilarCandidateCap)
	var candidates []*types.WikiPage
	dbQuery := onDemandCandidateBaseQuery(r.db.WithContext(ctx), proof, "od_sim").
		Select("od_sim.*").
		Where("od_sim.page_type IN ? AND od_sim.status <> ?", pageTypes, types.WikiPageStatusArchived)
	if r.db.Name() == "postgres" {
		dbQuery = dbQuery.
			Where("lower(od_sim.title) % ?", q).
			Clauses(clause.OrderBy{Expression: clause.Expr{
				SQL:  "similarity(lower(od_sim.title), ?) DESC, od_sim.id ASC",
				Vars: []any{q},
			}})
	} else {
		dbQuery = dbQuery.
			Where("lower(od_sim.title) LIKE ?", "%"+escapeLikePattern(q)+"%").
			Order("od_sim.slug ASC")
	}
	if err := dbQuery.Limit(candidateCap).Find(&candidates).Error; err != nil {
		return nil, err
	}
	out := make([]*types.WikiPageLite, 0, min(len(candidates), limit))
	for _, page := range candidates {
		if len(out) >= limit {
			break
		}
		admitted, err := verifyOnDemandCandidate(ctx, r.db, proof, state, page, false, true, true)
		if err != nil {
			return nil, err
		}
		if !admitted {
			continue
		}
		lite := wikiPageToLite(page)
		out = append(out, &lite)
	}
	return out, nil
}

func (r *wikiPageRepository) onDemandFindPagesByNormalizedTitles(
	ctx context.Context, proof *wikiGenerationProof, state *wikiPreservingGeneration,
	kbID, pageType string, identities []string,
) ([]*types.WikiPageLite, error) {
	identities = uniqNormalizedTitleIdentities(identities)
	if kbID == "" || pageType == "" || len(identities) == 0 {
		return nil, nil
	}
	if err := checkOnDemandReadBoundary(ctx, r.db, proof, state, kbID); err != nil {
		return nil, err
	}
	normSQL := strings.ReplaceAll(wikiNormalizedTitleSQL(r.db), "title", "od_norm.title")
	out := make([]*types.WikiPageLite, 0, len(identities))
	for start := 0; start < len(identities); start += wikiNormalizedTitleQueryChunk {
		end := min(start+wikiNormalizedTitleQueryChunk, len(identities))
		chunk := identities[start:end]
		var candidates []*types.WikiPage
		if err := onDemandCandidateBaseQuery(r.db.WithContext(ctx), proof, "od_norm").
			Select("od_norm.*").
			Where("od_norm.page_type = ? AND od_norm.status <> ? AND "+normSQL+" IN ?",
				pageType, types.WikiPageStatusArchived, chunk).
			Order("od_norm.slug ASC").
			Limit(wikiNormalizedTitleLookupLimit(len(chunk))).
			Find(&candidates).Error; err != nil {
			return nil, err
		}
		for _, page := range candidates {
			admitted, err := verifyOnDemandCandidate(ctx, r.db, proof, state, page, false, true, true)
			if err != nil {
				return nil, err
			}
			if !admitted {
				continue
			}
			lite := wikiPageToLite(page)
			out = append(out, &lite)
		}
	}
	return out, nil
}

func (r *wikiPageRepository) onDemandListByTypeRecent(
	ctx context.Context, proof *wikiGenerationProof, state *wikiPreservingGeneration,
	kbID, pageType string, limit int,
) ([]types.WikiIndexEntry, error) {
	BroadenWikiInputTrace(ctx)
	if limit <= 0 {
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}
	if err := checkOnDemandReadBoundary(ctx, r.db, proof, state, kbID); err != nil {
		return nil, err
	}
	candidateCap := min(limit*2, wikiOnDemandRecentCandidateCap)
	var candidates []*types.WikiPage
	if err := onDemandCandidateBaseQuery(r.db.WithContext(ctx), proof, "od_recent").
		Select("od_recent.*").
		Where("od_recent.page_type = ? AND od_recent.status <> ?", pageType, types.WikiPageStatusArchived).
		Order("od_recent.updated_at DESC, od_recent.id ASC").
		Limit(candidateCap).
		Find(&candidates).Error; err != nil {
		return nil, err
	}
	out := make([]types.WikiIndexEntry, 0, min(len(candidates), limit))
	for _, page := range candidates {
		if len(out) >= limit {
			break
		}
		admitted, err := verifyOnDemandCandidate(ctx, r.db, proof, state, page, false, true, true)
		if err != nil {
			return nil, err
		}
		if !admitted {
			continue
		}
		out = append(out, types.WikiIndexEntry{
			Slug:    page.Slug,
			Title:   page.Title,
			Summary: page.Summary,
		})
	}
	return out, nil
}

func (r *wikiPageRepository) onDemandListPagesByFolderIDs(
	ctx context.Context, proof *wikiGenerationProof, state *wikiPreservingGeneration, kbID string, folderIDs []string,
) ([]*types.WikiPage, error) {
	if len(folderIDs) == 0 {
		return nil, nil
	}
	if err := checkOnDemandReadBoundary(ctx, r.db, proof, state, kbID); err != nil {
		return nil, err
	}
	var candidates []*types.WikiPage
	if err := onDemandCandidateBaseQuery(r.db.WithContext(ctx), proof, "od_folder").
		Select("od_folder.*").
		Where("od_folder.folder_id IN ?", folderIDs).
		Order("od_folder.id ASC").
		Limit(wikiOnDemandFolderPageLimit + 1).
		Find(&candidates).Error; err != nil {
		return nil, err
	}
	if len(candidates) > wikiOnDemandFolderPageLimit {
		return nil, ErrWikiMCPUnverified
	}
	out := make([]*types.WikiPage, 0, len(candidates))
	for _, page := range candidates {
		admitted, err := verifyOnDemandCandidate(ctx, r.db, proof, state, page, false, true, true)
		if err != nil {
			return nil, err
		}
		if admitted {
			out = append(out, page)
		}
	}
	return out, nil
}
