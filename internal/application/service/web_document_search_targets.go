package service

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service/retriever"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
)

// NewWebDocumentSearchService wires first-party server policy and retrieval-only adapters.
func NewWebDocumentSearchService(db *gorm.DB, ws *access.WebWorkspaceAccessResolver,
	users interfaces.UserService, kbs interfaces.KnowledgeBaseService, knowledge interfaces.KnowledgeService,
	rows interfaces.KnowledgeRepository, chunks interfaces.ChunkRepository, shares interfaces.KBShareService,
	tenants interfaces.TenantRepository, models interfaces.ModelService, registry interfaces.RetrieveEngineRegistry,
	ownership retriever.TenantStoreOwnership,
) *WebDocumentSearchService {
	store := repository.NewEnterpriseAccessRepository(db)
	a := &webDocumentAdapters{
		workspaces: ws, store: store, kbs: kbs, knowledge: knowledge, rows: rows, chunks: chunks,
		shares: shares, tenants: tenants, models: models, registry: registry, ownership: ownership,
	}
	a.public = &access.WebPortalPublicResolver{
		Enabled: true, Directory: store, Store: store, Users: users,
		Employees: &repository.KnowHubWebUserEmployeeVerifier{DB: db},
	}
	return &WebDocumentSearchService{resolve: a.resolve, preview: a.previewDocument, project: a.projectContentTimes}
}

func (a *webDocumentAdapters) resolve(
	ctx context.Context,
	r WebDocumentSearchRequest,
) ([]webDocumentTarget, []string, error) {
	ws, err := a.workspaces.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces})
	if err != nil {
		return nil, nil, err
	}
	var reasons []string
	var targets []webDocumentTarget
	seen := map[string]bool{}
	seenKB := map[string]bool{}
	groups := map[string]int{}
	add := func(target *access.WebTextTarget, origin string) {
		descriptor := target.Descriptor()
		id := descriptor.ID
		owner := strconv.FormatUint(descriptor.TenantID, 10) + ":" + id
		key := owner + ":" + origin
		if !seen[key] && (r.Scope == "all" || r.KBID == id) {
			if index, exists := groups[owner]; exists {
				targets[index].alternatives = append(targets[index].alternatives, target)
			} else {
				groups[owner] = len(targets)
				targets = append(targets, webDocumentTarget{
					id: owner, grant: target, alternatives: []*access.WebTextTarget{target},
				})
			}
			seen[key] = true
			seenKB[id] = true
		}
	}
	for _, workspace := range ws.Workspaces() {
		if err := ws.Revalidate(ctx); err != nil {
			return nil, nil, err
		}
		tenant := workspace.TenantID()
		catalog := types.WithKnowledgeBaseCatalog(types.WithExecutionTenant(ctx, tenant), tenant)
		lookup := a.store.WebMemberPolicyLookup(ws, tenant)
		var kbs []*types.KnowledgeBase
		var e error
		if r.Scope == "current_kb" {
			// A single-KB request must not hydrate every sibling KB (and run
			// each sibling's source/private hooks) before applying its filter.
			var kb *types.KnowledgeBase
			kb, e = lookup.GetKnowledgeBaseByIDOnly(ctx, r.KBID)
			if e == nil {
				kbs = []*types.KnowledgeBase{kb}
			} else if errors.Is(e, gorm.ErrRecordNotFound) || errors.Is(e, access.ErrForbidden) ||
				errors.Is(e, types.ErrPrivateKnowledgeBase) {
				// This workspace need not own the requested shared/public KB.
				e = nil
			}
		} else {
			kbs, e = a.kbs.GetRepository().ListKnowledgeBasesByTenantID(catalog, tenant)
		}
		if e != nil {
			reasons = append(reasons, "membership_catalog_unavailable")
		} else {
			for _, kb := range kbs {
				if kb == nil || kb.Type != "document" || kb.TenantID != tenant ||
					r.Scope == "current_kb" && kb.ID != r.KBID {
					continue
				}
				// Reload the allowlisted policy/config header, never the generated profile.
				kb, e = lookup.GetKnowledgeBaseByIDOnly(ctx, kb.ID)
				if e != nil {
					if !errors.Is(e, types.ErrPrivateKnowledgeBase) {
						reasons = append(reasons, "member_target_unavailable")
					}
					continue
				}
				scope, e := access.NewWebKnowledgeReadScope(ctx, ws, []*types.KnowledgeBase{kb}, lookup,
					a.workspaces.KnowledgePolicy(), a.knowledge)
				if e != nil {
					if !errors.Is(e, access.ErrForbidden) {
						reasons = append(reasons, "member_target_unavailable")
					}
					continue
				}
				target, e := access.NewWebMemberTextTarget(ctx, scope, kb, a.store)
				if e == nil {
					add(target, "member")
				} else {
					reasons = append(reasons, "member_target_unavailable")
				}
			}
		}
		requested := ""
		if r.Scope == "current_kb" {
			requested = r.KBID
		}
		shared, capped, e := a.store.ListWebSharedCandidates(ctx, ws, tenant, requested, webDocumentTargetCap)
		if capped {
			reasons = append(reasons, "target_cap")
		}
		if e != nil {
			reasons = append(reasons, "share_catalog_unavailable")
			continue
		}
		for _, kb := range shared {
			if kb == nil {
				continue
			}
			if kb.Type != "document" || r.Scope == "current_kb" && kb.ID != r.KBID {
				continue
			}
			grant, e := access.ResolveWebSharedRead(ctx, ws, tenant, kb, a.store.WebSharedPolicyLookup(),
				a.shares, a.workspaces.KnowledgePolicy())
			if e != nil {
				if !errors.Is(e, access.ErrForbidden) {
					reasons = append(reasons, "shared_target_unavailable")
				}
				continue
			}
			target, e := grant.TextTarget(ctx, a.store)
			if e == nil {
				add(target, "share:"+strconv.FormatUint(tenant, 10))
			} else {
				reasons = append(reasons, "shared_target_unavailable")
			}
		}
	}
	var requested []string
	if r.Scope == "current_kb" {
		requested = []string{r.KBID}
	}
	publicCtx, publicDiagnostics := access.WithPortalDiagnostics(ctx)
	public, e := a.public.Resolve(publicCtx, requested)
	if publicDiagnostics.Truncated() {
		reasons = append(reasons, "target_cap")
	}
	if publicDiagnostics.Partial() {
		reasons = append(reasons, "public_target_unavailable")
	}
	if e != nil {
		reasons = append(reasons, "public_catalog_unavailable")
	} else {
		for _, grant := range public {
			add(grant.TextTarget(), "public")
		}
	}
	if r.Scope == "current_kb" && !seenKB[r.KBID] {
		return nil, nil, access.ErrForbidden
	}
	for i := range targets {
		alternatives := slices.Clone(targets[i].alternatives)
		targets[i].search = func(branch context.Context, query string) ([]WebDocumentHit, []string, error) {
			return a.searchAlternatives(branch, alternatives, query)
		}
	}
	return targets, reasons, nil
}

// Alternatives never create a broader grant context. Select one independently
// live concrete provenance per document and retain it through output validation.
func (a *webDocumentAdapters) searchAlternatives(ctx context.Context, alternatives []*access.WebTextTarget,
	query string,
) ([]WebDocumentHit, []string, error) {
	ctx, err := a.withVectorThreshold(ctx)
	if err != nil {
		return nil, nil, err
	}
	union, err := access.NewWebTextTargetUnion(alternatives...)
	if err != nil {
		return nil, nil, err
	}
	assignment, notes, ranked, err := a.rankedDocuments(ctx, union, query)
	filenameOnly := false
	if err != nil {
		if ctx.Err() != nil {
			return nil, append(notes, "timeout"), ctx.Err()
		}
		notes = append(notes, "body_unavailable")
		ranked = false
		filenameOnly = true
	}
	var assigned [][]string
	if ranked {
		assigned = assignment.IDs
	}
	if !ranked {
		assigned = make([][]string, len(alternatives))
		seen := map[string]bool{}
		valid := false
		for index, target := range alternatives {
			var ids []string
			var capped bool
			var err error
			if filenameOnly {
				ids, capped, err = a.matchingFileNames(ctx, target, query)
			} else {
				ids, capped, err = a.targetDocuments(ctx, target)
			}
			if err != nil {
				if ctx.Err() != nil {
					return nil, []string{"timeout"}, ctx.Err()
				}
				continue
			}
			valid = true
			if !filenameOnly {
				matching, nameCapped, nameErr := a.matchingFileNames(ctx, target, query)
				if nameErr != nil {
					notes = append(notes, "filename_catalog_unavailable")
				} else {
					ids = append(matching, ids...)
				}
				capped = capped || nameCapped
			}
			if capped {
				notes = append(notes, "candidate_cap")
			}
			for _, id := range ids {
				if seen[id] {
					continue
				}
				if _, _, err := a.document(ctx, target, id); err != nil {
					continue
				}
				seen[id] = true
				assigned[index] = append(assigned[index], id)
			}
		}
		if !valid {
			return nil, notes, access.ErrForbidden
		}
	}
	var hits []WebDocumentHit
	for index, ids := range assigned {
		if len(ids) == 0 {
			continue
		}
		rows, reasons, err := a.searchDocuments(ctx, alternatives[index], query, ids, filenameOnly)
		notes = append(notes, reasons...)
		if err != nil {
			notes = append(notes, "document_unavailable")
			continue
		}
		if ranked {
			for i := range rows {
				rows[i].score += assignment.Scores[rows[i].DocumentID]
			}
		}
		hits = append(hits, rows...)
	}
	return hits, notes, nil
}

func (a *webDocumentAdapters) targetDocuments(
	ctx context.Context,
	target *access.WebTextTarget,
) ([]string, bool, error) {
	selection, err := target.Documents(ctx)
	if err != nil {
		return nil, false, err
	}
	if selection.Mode == access.WebDocumentsNone {
		return []string{}, false, nil
	}
	if selection.Mode == access.WebDocumentsSelected {
		return slices.Clone(selection.IDs[:min(256, len(selection.IDs))]), len(selection.IDs) > 256, nil
	}
	catalog, ok := a.rows.(interface {
		ListKnowledgePageIdentities(context.Context, uint64, string, *types.Pagination,
			types.KnowledgeListFilter) ([]string, int64, error)
	})
	if !ok {
		return nil, false, access.ErrForbidden
	}
	read, err := target.Context(ctx)
	if err != nil {
		return nil, false, err
	}
	d := target.Descriptor()
	ids, total, err := catalog.ListKnowledgePageIdentities(read, d.TenantID, d.ID,
		&types.Pagination{Page: 1, PageSize: 256}, types.KnowledgeListFilter{})
	return ids, total > int64(len(ids)), err
}

func (a *webDocumentAdapters) searchDocuments(ctx context.Context, target *access.WebTextTarget,
	query string, ids []string, filenameOnly bool,
) ([]WebDocumentHit, []string, error) {
	ctx, finishBody := beginWebSearchStage(ctx, "body")
	defer finishBody()
	if len(ids) == 0 {
		return []WebDocumentHit{}, nil, nil
	}
	config, err := a.store.LoadWebRetrievalConfig(ctx, target)
	if err != nil {
		return nil, nil, err
	}
	var notes []string
	adapters, err := a.engine(ctx, target, config)
	if err != nil {
		return nil, nil, err
	}
	d := target.Descriptor()
	var engine access.DocumentRetriever
	var engineErr error
	var embedding []float32
	var modelProof func(context.Context) error
	bodyInitialized := false
	initializeBody := func() {
		if bodyInitialized {
			return
		}
		bodyInitialized = true
		engineCtx, finishEngine := beginWebSearchStage(ctx, "engine_prepare")
		defer finishEngine()
		engine, engineErr = adapters.Engine(engineCtx, d)
		if config.IndexingStrategy.VectorEnabled && config.EmbeddingModelID != "" {
			embedCtx, finishEmbedding := beginWebSearchStage(engineCtx, "embedding_prepare")
			modelProof, err = a.modelReadProof(embedCtx, d)
			if err == nil {
				embedding, err = adapters.Embed(embedCtx, d, query)
			}
			finishEmbedding()
			if err != nil {
				notes = append(notes, "embedding_unavailable")
			}
		} else if config.IndexingStrategy.VectorEnabled {
			notes = append(notes, "embedding_unavailable")
		}
	}
	var bodyBatch *repository.WebPendingWikiBodyBatch
	if !filenameOnly {
		bodyBatch = a.store.PrepareWebPendingWikiBodyBatch(ctx, target, ids)
	}
	var hits []WebDocumentHit
	for _, id := range ids {
		if ctx.Err() != nil {
			notes = append(notes, "timeout")
			break
		}
		documentCtx, finishDocument := beginWebSearchStage(ctx, "body_document")
		row, read, e := a.document(documentCtx, target, id)
		finishDocument()
		if e != nil {
			notes = append(notes, "document_unavailable")
			continue
		}
		if strings.Contains(strings.ToLower(row.Title), strings.ToLower(query)) ||
			strings.Contains(strings.ToLower(row.FileName), strings.ToLower(query)) {
			hit, e := a.hit(ctx, target, config, row, nil, query)
			if e == nil {
				hit.score = 2
				hits = append(hits, hit)
			}
		}
		if filenameOnly {
			continue
		}
		var bodyFence string
		if row.ParseStatus != types.ParseStatusCompleted {
			var readyErr error
			if row.ParseStatus == types.ParseStatusFinalizing {
				bodyFence, readyErr = bodyBatch.Fence(read, id)
			}
			if bodyFence == "" || readyErr != nil {
				notes = append(notes, "index_not_ready")
				continue
			}
		}
		if row.Type != "file" && row.Type != types.KnowledgeTypeManual && row.Type != "url" && row.Type != "file_url" {
			notes = append(notes, "body_type_unavailable")
			continue
		}
		enabled := true
		presenceCtx, finishPresence := beginWebSearchStage(read, "body_presence")
		_, textChunks, readErr := a.chunks.ListPagedChunksByKnowledgeID(
			presenceCtx,
			row.TenantID,
			id,
			&types.Pagination{
				Page:     1,
				PageSize: 1,
			},
			[]types.ChunkType{types.ChunkTypeText},
			nil,
			"",
			"",
			"asc",
			row.Type,
			&enabled,
		)
		finishPresence()
		if readErr != nil {
			observeWebSearchFailure(ctx, "chunk_page", readErr)
			notes = append(notes, "body_unavailable")
			continue
		}
		if textChunks == 0 {
			notes = append(notes, "index_not_ready")
			continue
		}
		initializeBody()
		if engineErr != nil {
			observeWebSearchFailure(ctx, "engine", engineErr)
			notes = append(notes, "body_unavailable")
			continue
		}
		modes := []types.RetrieverType{}
		if config.IndexingStrategy.KeywordEnabled {
			modes = append(modes, types.KeywordsRetrieverType)
		}
		if len(embedding) > 0 {
			modes = append(modes, types.VectorRetrieverType)
		}
		if len(modes) == 0 {
			observeWebSearchFailure(ctx, "retrieval_modes", nil)
			notes = append(notes, "body_unavailable")
		}
		for _, mode := range modes {
			params := types.RetrieveParams{
				Query: query, KnowledgeBaseIDs: []string{d.ID}, KnowledgeIDs: []string{id},
				TopK: 4, RetrieverType: mode, Embedding: embedding, ExcludeGeneratedQuestionKBIDs: []string{d.ID},
			}
			if mode == types.VectorRetrieverType {
				params.Threshold = webVectorThreshold(ctx)
			}
			if access.WebTextCanonicalBindingRequired(read) || row.ParseStatus == types.ParseStatusFinalizing {
				if retriever.NativeWebCanonicalEngine(engine) == nil {
					observeWebSearchFailure(ctx, "native_engine", nil)
					notes = append(notes, "body_unavailable")
					continue
				}
			}
			stage := "keyword_retrieve"
			if mode == types.VectorRetrieverType {
				stage = "vector_retrieve"
			}
			retrieveCtx, finishRetrieve := beginWebSearchStage(read, stage)
			groups, e := engine.Retrieve(retrieveCtx, params)
			finishRetrieve()
			if e != nil {
				observeWebSearchFailure(ctx, "retrieve", e)
				notes = append(notes, "body_unavailable")
				continue
			}
			for _, group := range groups {
				if group == nil || group.Error != nil {
					var failure error
					if group != nil {
						failure = group.Error
					}
					observeWebSearchFailure(ctx, "retrieval_group", failure)
					notes = append(notes, "body_unavailable")
					continue
				}
				for rank, candidate := range group.Results {
					if candidate == nil || candidate.KnowledgeID != id || candidate.KnowledgeBaseID != d.ID ||
						candidate.SourceType != types.ChunkSourceType {
						return nil, nil, access.ErrForbidden
					}
					chunkCtx, finishChunk := beginWebSearchStage(read, "chunk_hydrate")
					chunk, e := a.chunks.GetChunkByID(chunkCtx, d.TenantID, candidate.ChunkID)
					finishChunk()
					if e != nil || chunk == nil || chunk.Content != candidate.Content {
						observeWebSearchFailure(ctx, "canonical_chunk", e)
						notes = append(notes, "body_unavailable")
						continue
					}
					engineProof := func(current context.Context) error {
						_, err := adapters.Engine(current, d)
						return err
					}
					bodyProof := func(current context.Context) error {
						if row.ParseStatus == types.ParseStatusFinalizing {
							freshFence, err := bodyBatch.Revalidate(current, id)
							if err != nil || freshFence != bodyFence {
								return access.ErrForbidden
							}
						}
						return nil
					}
					hit, e := a.hit(ctx, target, config, row, chunk, query, modelProof, engineProof, bodyProof)
					if e == nil {
						if row.ParseStatus == types.ParseStatusFinalizing {
							bodyBatch.RetainForOutput(id)
						}
						hit.score += 1 / float64(61+rank)
						hits = append(hits, hit)
					} else {
						observeWebSearchFailure(ctx, "hit", e)
						notes = append(notes, "body_unavailable")
					}
				}
			}
		}
	}
	if ctx.Err() != nil {
		notes = append(notes, "timeout")
	} else {
		actual, err := a.store.LoadWebRetrievalConfig(access.WithoutPortalSnapshotReads(ctx), target)
		if err != nil || !reflect.DeepEqual(actual, config) {
			return nil, nil, access.ErrForbidden
		}
	}
	_, finishDedupe := beginWebSearchStage(ctx, "hit_dedupe")
	defer finishDedupe()
	best := map[string]WebDocumentHit{}
	for _, hit := range hits {
		prior, exists := best[hit.DocumentID]
		if !exists {
			best[hit.DocumentID] = hit
			continue
		}
		if hit.Snippet != "" && prior.Snippet == "" {
			hit.score = max(hit.score, prior.score) + 0.1
			best[hit.DocumentID] = hit
		} else if prior.Snippet != "" && hit.Snippet == "" {
			prior.score = max(hit.score, prior.score) + 0.1
			best[hit.DocumentID] = prior
		} else if hit.score > prior.score {
			best[hit.DocumentID] = hit
		}
	}
	hits = hits[:0]
	for _, hit := range best {
		hits = append(hits, hit)
	}
	return hits, notes, nil
}

func (a *webDocumentAdapters) previewDocument(ctx context.Context, id, hitID string) (*WebDocumentPreview, error) {
	ctx, finishPreview := beginWebSearchStage(ctx, "preview")
	defer finishPreview()
	bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	// Authenticate before probing document-to-KB identity metadata.
	if _, err := a.workspaces.Resolve(bounded, nil); err != nil {
		return nil, err
	}
	kb, err := a.store.LookupPortalDocumentKB(bounded, id)
	if err != nil {
		return nil, err
	}
	// Reuse the exact target admission path; no client claim chooses its owner.
	targets, _, err := a.resolve(bounded, WebDocumentSearchRequest{Scope: "current_kb", KBID: kb})
	if err != nil {
		return nil, err
	}
	var admitted *access.WebTextTarget
	var config *repository.WebRetrievalConfig
	var row *types.Knowledge
	var read context.Context
	var candidates []*access.WebTextTarget
	var admissionTimeout error
	for _, target := range targets {
		if len(target.alternatives) == 0 {
			candidates = append(candidates, target.grant)
		} else {
			candidates = append(candidates, target.alternatives...)
		}
	}
	for _, target := range candidates {
		if err := bounded.Err(); err != nil {
			return nil, err
		}
		row, read, err = a.document(bounded, target, id)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				admissionTimeout = err
			}
			continue
		}
		config, err = a.store.LoadWebRetrievalConfig(bounded, target)
		if err == nil {
			admitted = target
			break
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			admissionTimeout = err
		}
	}
	if admitted == nil {
		if err := bounded.Err(); err != nil {
			return nil, err
		}
		if admissionTimeout != nil {
			return nil, admissionTimeout
		}
		return nil, access.ErrForbidden
	}
	var previewProof func(context.Context) error
	if row.ParseStatus == types.ParseStatusFinalizing {
		batch := a.store.PrepareWebPendingWikiBodyBatch(bounded, admitted, []string{id})
		fence, err := batch.Fence(read, id)
		if err != nil {
			return nil, err
		}
		batch.RetainForOutput(id)
		previewProof = func(current context.Context) error {
			fresh, err := batch.Revalidate(current, id)
			if err != nil || fence != fresh {
				return access.ErrForbidden
			}
			return nil
		}
	}
	meta, err := a.hit(bounded, admitted, config, row, nil, "", previewProof)
	if err != nil {
		return nil, err
	}
	loadChunks := func() ([]*types.Chunk, int64, error) {
		pageRead, finishPage := beginWebSearchStage(read, "preview_read")
		defer finishPage()
		var chunks []*types.Chunk
		var total int64
		err := types.ReadExactPublishedPage(pageRead, id, func(page context.Context) error {
			enabled := true
			var err error
			if pager, ok := a.chunks.(interface {
				ListWebDocumentTextPage(context.Context, uint64, string, string, int) ([]*types.Chunk, int64, error)
			}); ok {
				chunks, total, err = pager.ListWebDocumentTextPage(page, row.TenantID, id, row.KnowledgeBaseID, 100)
			} else {
				chunks, total, err = a.chunks.ListPagedChunksByKnowledgeID(page, row.TenantID, id,
					&types.Pagination{Page: 1, PageSize: 100}, []types.ChunkType{types.ChunkTypeText},
					nil, "", "", "asc", row.Type, &enabled)
			}
			if err != nil {
				return err
			}
			if hitID != "" &&
				!slices.ContainsFunc(chunks, func(c *types.Chunk) bool { return c != nil && c.ID == hitID }) {
				matches, err := a.store.WebDocumentChunkMatches(page, admitted, id, hitID)
				if err != nil {
					return err
				}
				if !matches {
					return access.ErrForbidden
				}
				chunk, err := a.chunks.GetChunkByID(page, row.TenantID, hitID)
				if err != nil {
					return err
				}
				if len(chunks) >= 100 {
					chunks = chunks[:99]
				}
				chunks = append(chunks, chunk)
			}
			return nil
		})
		return chunks, total, err
	}
	chunks, total, err := loadChunks()
	if err != nil {
		return nil, err
	}
	preview := &WebDocumentPreview{
		Document: meta,
		Chunks:   []WebDocumentHit{},
		Meta:     WebDocumentSearchMeta{Reasons: []string{}},
	}
	previewBytes := 0
	for _, chunk := range chunks {
		if chunk == nil {
			return nil, access.ErrForbidden
		}
		hit, err := a.hit(bounded, admitted, config, row, chunk, "")
		if err != nil {
			return nil, err
		}
		// Preview supplies bounded original chunk text, not search-window text.
		if len(chunk.Content) > 64*1024 || previewBytes+len(chunk.Content) > 1024*1024 {
			preview.Meta.Partial = true
			preview.Meta.Truncated = true
			continue
		}
		previewBytes += len(chunk.Content)
		hit.Snippet, err = access.SanitizePortalOutputText(chunk.Content)
		if err != nil {
			return nil, err
		}
		hit.Redacted = hit.Snippet != chunk.Content
		preview.Chunks = append(preview.Chunks, hit)
	}
	if total > int64(len(chunks)) {
		preview.Meta.Partial = true
		preview.Meta.Truncated = true
	}
	if preview.Meta.Truncated {
		preview.Meta.Reasons = append(preview.Meta.Reasons, "preview_cap")
	}
	// The metadata belongs to one document, regardless of chunk count. Keep
	// document/file proofs per I/O stage and compare one fresh bounded page,
	// rather than rehashing the same publication once for every chunk DTO.
	projected, notes := a.projectContentTimes(bounded, []WebDocumentHit{meta})
	// A preview is a single exact document; any failed fresh proof invalidates
	// the entire preview, including its optional metadata.
	if len(projected) != 1 {
		if bounded.Err() != nil {
			return nil, bounded.Err()
		}
		if slices.Contains(notes, "timeout") {
			return nil, context.DeadlineExceeded
		}
		return nil, access.ErrForbidden
	}
	fresh, freshTotal, err := loadChunks()
	if err != nil {
		return nil, err
	}
	if freshTotal != total || !reflect.DeepEqual(fresh, chunks) {
		return nil, access.ErrForbidden
	}
	if err = meta.validate(
		repository.WithFreshWebPendingWikiBodyProof(access.WithoutPortalSnapshotReads(bounded)),
	); err != nil {
		return nil, err
	}
	preview.Document = projected[0]
	for i := range preview.Chunks {
		preview.Chunks[i].ContentUpdatedAt = projected[0].ContentUpdatedAt
		preview.Chunks[i].ContentUpdatedAtSource = projected[0].ContentUpdatedAtSource
	}
	if len(notes) > 0 {
		preview.Meta.Partial = true
		preview.Meta.Reasons = append(preview.Meta.Reasons, notes...)
	}
	return preview, nil
}
