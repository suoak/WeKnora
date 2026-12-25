package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
)

var errWebQueryEmbeddingEmpty = errors.New("embedding model returned an empty query vector")

// webEmbeddingCacheEntry computes one query vector at most once across the
// compatible knowledge-base branches that share an opaque embedding identity.
type webEmbeddingCacheEntry struct {
	once   sync.Once
	vector []float32
	err    error
}

// webEmbeddingCache is scoped to one strict multi-KB search call.
type webEmbeddingCache struct {
	mu      sync.Mutex
	entries map[string]*webEmbeddingCacheEntry
}

func newWebEmbeddingCache() *webEmbeddingCache {
	return &webEmbeddingCache{entries: map[string]*webEmbeddingCacheEntry{}}
}

func (c *webEmbeddingCache) entry(key string) *webEmbeddingCacheEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[key]
	if entry == nil {
		entry = &webEmbeddingCacheEntry{}
		c.entries[key] = entry
	}
	return entry
}

func (c *webEmbeddingCache) seed(key string, vector []float32) {
	entry := c.entry(key)
	entry.once.Do(func() {
		entry.vector = slices.Clone(vector)
	})
}

func (c *webEmbeddingCache) get(key string, load func() ([]float32, error)) ([]float32, error) {
	entry := c.entry(key)
	entry.once.Do(func() {
		entry.vector, entry.err = load()
	})
	if entry.err != nil {
		return nil, entry.err
	}
	if len(entry.vector) == 0 {
		return nil, errWebQueryEmbeddingEmpty
	}
	// Drivers may retain and mutate RetrieveParams.Embedding, so every branch
	// receives its own copy of the shared vector.
	return slices.Clone(entry.vector), nil
}

// shareableWebEmbeddingKey reports whether an embedding identity key proves a
// compatible vector space. Unresolved identities are never shared.
func shareableWebEmbeddingKey(key string) bool {
	return key != "" && !strings.HasPrefix(key, "unresolved:")
}

func (s *knowledgeBaseService) computeWebQueryEmbedding(
	ctx context.Context, kb *types.KnowledgeBase, queryText string,
) ([]float32, error) {
	if kb == nil {
		return nil, access.ErrForbidden
	}
	// Only verified KB owner execution changes tenant scope; WithExecutionTenant
	// preserves the authenticated caller, session, agent and chat-model context.
	ownerCtx := types.WithExecutionTenant(ctx, kb.TenantID)
	vector, err := s.GetQueryEmbedding(ownerCtx, kb.ID, queryText)
	if err != nil {
		return nil, err
	}
	if len(vector) == 0 {
		return nil, errWebQueryEmbeddingEmpty
	}
	return vector, nil
}

// webScopedGroupValidatedKey marks a strict Web group context whose same-tenant
// and same-embedding-identity membership was already validated by the grouping
// key, so the generic multi-KB consistency guard does not re-resolve models.
type webScopedGroupValidatedKey struct{}

// webKnowledgeSearchFanoutLimit bounds concurrent strict Web knowledge-base
// search groups. Groups are already co-located by tenant, embedding identity
// and document-filter semantics, so this stays well below the previous
// per-knowledge-base fan-out while keeping bounded pressure on shared stores.
const webKnowledgeSearchFanoutLimit = 6

// webSearchGroupKey is the safety key for grouping strict Web KB branches.
// Tenants are never combined: each group runs in exactly one KB owner tenant.
// Embedding identity must be resolved and shareable for vector groups; an
// unresolved identity stays isolated so a query vector is never shared across
// unproven model configurations. The document-filter key keeps an explicit
// document selection from widening a full-KB branch (or vice versa), and the
// KB type keeps FAQ index routing separate from document retrieval.
type webSearchGroupKey struct {
	tenantID    uint64
	modelKey    string
	filterKey   string
	kbType      string
	needsVector bool
	isolatedID  string
}

type webSearchGroup struct {
	key    webSearchGroupKey
	tenant uint64
	ids    []string
	filter []string
	kbs    []*types.KnowledgeBase
}

// Web searches split by authoritative KB owner and policy before reaching a
// driver. The caller and chat-model contexts stay attached to every branch.
// Compatible KBs are searched in bounded same-tenant groups; an explicit
// document filter is never merged into a full-KB branch for another KB.
func (s *knowledgeBaseService) searchWebKnowledgeBases(ctx context.Context, primaryID string,
	ids []string, params types.SearchParams,
) ([]*types.SearchResult, error) {
	// Bound authorization, identity resolution and retrieval with one deadline.
	// A shorter caller/parent deadline always wins (context.WithTimeout keeps it).
	ctx, cancel := context.WithTimeout(ctx, access.WebKnowledgeSearchTimeout())
	defer cancel()
	scope, strict, scopeErr := access.WebKnowledgeReadScopeFromContext(ctx)
	if scopeErr != nil {
		return nil, scopeErr
	}
	if !strict || scope == nil {
		return nil, access.ErrForbidden
	}
	targetIDs := uniqueNonEmptyStrings(ids)
	if primaryID == "" || !slices.Contains(targetIDs, primaryID) {
		return nil, access.ErrForbidden
	}

	// Verify every requested KB owner binding and load its metadata before any
	// model metadata or retrieval call. An unauthorized target fails the whole
	// search closed rather than silently narrowing coverage.
	loaded := make(map[string]*types.KnowledgeBase, len(targetIDs))
	for _, id := range targetIDs {
		owner := scope.KnowledgeBaseTenant(id)
		if owner == 0 {
			return nil, access.ErrForbidden
		}
		if err := scope.CheckKnowledgeBase(ctx, id, owner); err != nil {
			return nil, err
		}
		kb, err := s.GetKnowledgeBaseByIDOnly(ctx, id)
		if err != nil || kb == nil || kb.ID != id || kb.TenantID != owner {
			return nil, access.ErrForbidden
		}
		loaded[id] = kb
	}

	// Resolve and validate every branch's document filter before any model
	// metadata, embedding or retrieval call. Explicit documents are split by
	// their authoritative KB owner; a KB named only by other branches' documents
	// is skipped rather than widened to a whole-KB search.
	documentFilters, active, err := s.prevalidateWebSearchDocuments(
		ctx, scope, loaded, targetIDs, params.KnowledgeIDs,
	)
	if err != nil {
		return nil, err
	}

	// Resolve opaque routing identities only for active KBs that will run
	// vector retrieval, and only after all owner and document bindings above
	// were verified.
	needsVector := make(map[string]bool, len(targetIDs))
	vectorKBs := make([]*types.KnowledgeBase, 0, len(targetIDs))
	for _, id := range targetIDs {
		if !active[id] {
			continue
		}
		kb := loaded[id]
		if !params.DisableVectorMatch && hasEmbeddingModel(kb) {
			needsVector[id] = true
			vectorKBs = append(vectorKBs, kb)
		}
	}
	keys := map[string]string{}
	if len(vectorKBs) > 0 {
		keys = s.ResolveEmbeddingModelKeys(ctx, vectorKBs)
	}

	// Pick one deterministic representative per compatible identity: the primary
	// KB when it belongs to that vector space, otherwise the first requested KB
	// in the group. This decides which owner context loads the model without
	// depending on goroutine scheduling.
	representative := make(map[string]*types.KnowledgeBase, len(vectorKBs))
	if needsVector[primaryID] {
		if key := keys[primaryID]; shareableWebEmbeddingKey(key) {
			representative[key] = loaded[primaryID]
		}
	}
	for _, id := range targetIDs {
		if !needsVector[id] {
			continue
		}
		key := keys[id]
		if !shareableWebEmbeddingKey(key) {
			continue
		}
		if _, ok := representative[key]; !ok {
			representative[key] = loaded[id]
		}
	}

	cache := newWebEmbeddingCache()
	// A preprovided vector is trusted only when the primary KB itself needs
	// vector retrieval and its identity key is compatible/resolved. Compatible
	// branches reuse it; incompatible or unresolved identities compute their own.
	if len(params.QueryEmbedding) > 0 && needsVector[primaryID] {
		if key := keys[primaryID]; shareableWebEmbeddingKey(key) {
			cache.seed(key, params.QueryEmbedding)
		}
	}

	// Build same-tenant, same-identity and same-document-filter groups. Vector
	// groups require a resolved shareable identity; unresolved identities and
	// non-shareable configurations stay on isolated single-KB branches, so a
	// query vector is never reused across unproven model configurations.
	// Non-vector (keyword-only / wiki / graph) KBs stay isolated single-KB
	// branches too: they never join a vector group and never trigger extra
	// embedding-model metadata resolution.
	groupsByKey := make(map[webSearchGroupKey]*webSearchGroup)
	groupOrder := make([]webSearchGroupKey, 0, len(targetIDs))
	for _, id := range targetIDs {
		if !active[id] {
			continue
		}
		kb := loaded[id]
		filter := uniqueNonEmptyStrings(documentFilters[id])
		filterKey := ""
		if len(filter) > 0 {
			sorted := slices.Clone(filter)
			slices.Sort(sorted)
			filterKey = strings.Join(sorted, "\x00")
		}
		key := webSearchGroupKey{
			tenantID: kb.TenantID, modelKey: keys[id], filterKey: filterKey,
			kbType: kb.Type, needsVector: needsVector[id],
		}
		if key.needsVector && !shareableWebEmbeddingKey(key.modelKey) {
			key.isolatedID = id
		}
		if !key.needsVector {
			// Non-vector (keyword-only / wiki / graph) KBs keep their existing
			// single-KB branch: never merged with vector groups and never
			// triggering extra embedding-model metadata resolution.
			key.isolatedID = id
		}
		group := groupsByKey[key]
		if group == nil {
			group = &webSearchGroup{key: key, tenant: kb.TenantID, filter: filter}
			groupsByKey[key] = group
			groupOrder = append(groupOrder, key)
		}
		group.ids = append(group.ids, id)
		group.kbs = append(group.kbs, kb)
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	var firstTimeoutErr error
	var firstOtherErr error
	var results []*types.SearchResult
	semaphore := make(chan struct{}, webKnowledgeSearchFanoutLimit)
	recordErr := func(err error) {
		if err == nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		// An explicit authorization/coverage denial is never relabeled a
		// timeout, even if the shared budget expired around the same moment.
		if errors.Is(err, access.ErrForbidden) || errors.Is(err, access.ErrUnauthorized) ||
			errors.Is(err, access.ErrWebKnowledgeCoverageIncomplete) &&
				!access.IsWebKnowledgeCoverageTimeout(err) {
			if firstOtherErr == nil {
				firstOtherErr = err
			}
			return
		}
		// A group failing because the search budget or a provider call hit its
		// deadline is a coverage timeout, never an authorization denial.
		if access.IsWebKnowledgeCoverageTimeout(err) || errors.Is(err, context.DeadlineExceeded) ||
			ctx.Err() == context.DeadlineExceeded || pgRetrievalTimeout(err) {
			if firstTimeoutErr == nil {
				firstTimeoutErr = err
			}
			return
		}
		if firstOtherErr == nil {
			firstOtherErr = err
		}
	}
	for _, key := range groupOrder {
		group := groupsByKey[key]
		if len(group.ids) == 0 {
			continue
		}
		wg.Add(1)
		go func(group *webSearchGroup) {
			defer wg.Done()
			select {
			case semaphore <- struct{}{}:
				defer func() { <-semaphore }()
			case <-ctx.Done():
				recordErr(ctx.Err())
				return
			}
			groupPrimary := group.ids[0]
			if slices.Contains(group.ids, primaryID) {
				groupPrimary = primaryID
			}
			branch := params
			branch.KnowledgeBaseIDs = append([]string(nil), group.ids...)
			branch.KnowledgeIDs = append([]string(nil), group.filter...)
			if group.key.needsVector {
				cacheKey := group.key.modelKey
				kb := representative[group.key.modelKey]
				if group.key.isolatedID != "" {
					cacheKey = "isolated:" + group.key.isolatedID
					kb = loaded[group.key.isolatedID]
				}
				vector, err := cache.get(cacheKey, func() ([]float32, error) {
					return s.computeWebQueryEmbedding(ctx, kb, params.QueryText)
				})
				if err != nil {
					recordErr(err)
					return
				}
				branch.QueryEmbedding = vector
			} else {
				branch.QueryEmbedding = nil
			}
			rows, err := s.hybridSearchScopedWebGroup(ctx, groupPrimary, group.kbs, group.filter, branch, scope)
			if err != nil {
				recordErr(err)
				return
			}
			mu.Lock()
			for rank, row := range rows {
				if row != nil {
					resultCopy := *row
					resultCopy.Score = 1 / float64(60+rank+1)
					results = append(results, &resultCopy)
				}
			}
			mu.Unlock()
		}(group)
	}
	wg.Wait()
	mu.Lock()
	timeoutErr, otherErr := firstTimeoutErr, firstOtherErr
	mu.Unlock()
	if otherErr != nil {
		// A non-timeout failure is a coverage/authorization failure, not a
		// budget timeout, and keeps the access_denied classification.
		return nil, fmt.Errorf("knowledge coverage incomplete: %w",
			errors.Join(otherErr, access.ErrWebKnowledgeCoverageIncomplete))
	}
	if timeoutErr != nil {
		return nil, fmt.Errorf("knowledge coverage incomplete: %w",
			access.NewWebKnowledgeCoverageTimeoutError(timeoutErr))
	}
	// Recheck the combined closure after all branches finish, including empty
	// searches. Earlier successful branches may have outlived a permission change.
	if err := scope.ValidateOutput(ctx); err != nil {
		if ctx.Err() == context.DeadlineExceeded || access.IsWebKnowledgeCoverageTimeout(err) {
			return nil, fmt.Errorf("knowledge coverage incomplete: %w",
				access.NewWebKnowledgeCoverageTimeoutError(err))
		}
		if errors.Is(err, access.ErrWebKnowledgeCoverageIncomplete) {
			return nil, fmt.Errorf("knowledge coverage incomplete: %w", err)
		}
		return nil, err
	}
	slices.SortStableFunc(results, func(a, b *types.SearchResult) int {
		if a.Score > b.Score {
			return -1
		}
		if a.Score < b.Score {
			return 1
		}
		if a.KnowledgeBaseID < b.KnowledgeBaseID {
			return -1
		}
		if a.KnowledgeBaseID > b.KnowledgeBaseID {
			return 1
		}
		return 0
	})
	seen := map[string]bool{}
	unique := results[:0]
	for _, result := range results {
		identity := result.KnowledgeBaseID + "\x00" + result.ID
		if !seen[identity] {
			seen[identity] = true
			unique = append(unique, result)
		}
	}
	return unique[:min(len(unique), normalizedMatchCount(params.MatchCount))], nil
}

// pgRetrievalTimeout reports a Postgres retrieval error whose text carries a
// timeout/deadline wording (the repository logs and returns the driver error;
// AppError wrapping in store fan-out can hide the sentinel from errors.Is).
func pgRetrievalTimeout(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "context deadline exceeded") ||
		strings.Contains(msg, "timeout:") ||
		strings.Contains(msg, "timed out")
}

// hybridSearchScopedWebGroup executes one strict Web group in exactly one
// tenant. It repeats live KB and document authorization, then runs the same
// retrieval/fusion/result-validation path as HybridSearch without dispatching
// back into searchWebKnowledgeBases (no recursive multi-KB dispatch).
func (s *knowledgeBaseService) hybridSearchScopedWebGroup(
	ctx context.Context,
	primaryID string,
	kbs []*types.KnowledgeBase,
	filterIDs []string,
	params types.SearchParams,
	scope *access.WebKnowledgeReadScope,
) ([]*types.SearchResult, error) {
	if len(kbs) == 0 || scope == nil {
		return nil, access.ErrForbidden
	}
	tenantID := kbs[0].TenantID
	groupIDs := make([]string, 0, len(kbs))
	allowedKB := make(map[string]bool, len(kbs))
	for _, kb := range kbs {
		if kb == nil || kb.TenantID != tenantID {
			return nil, access.ErrForbidden
		}
		if err := scope.CheckKnowledgeBase(ctx, kb.ID, kb.TenantID); err != nil {
			return nil, err
		}
		// Re-read the live document selection so a narrowed/denied selection
		// cannot be widened by a stale prevalidated group filter.
		selection, err := scope.Documents(ctx, kb.ID, kb.TenantID)
		if err != nil {
			return nil, err
		}
		if selection.Mode == access.WebDocumentsNone {
			return nil, access.ErrForbidden
		}
		if selection.Mode == access.WebDocumentsSelected {
			// A narrowed live selection cannot be widened by a stale group
			// filter: either the filter is absent (would become whole-KB) or it
			// names a document outside the live allow-set.
			if len(filterIDs) == 0 {
				return nil, access.ErrForbidden
			}
			for _, documentID := range filterIDs {
				if !slices.Contains(selection.IDs, documentID) {
					return nil, access.ErrForbidden
				}
			}
		}
		groupIDs = append(groupIDs, kb.ID)
		allowedKB[kb.ID] = true
	}
	for _, documentID := range filterIDs {
		row, err := s.kgRepo.GetKnowledgeByIDOnly(ctx, documentID)
		if err != nil || row == nil || !allowedKB[row.KnowledgeBaseID] || row.TenantID != tenantID {
			return nil, access.ErrForbidden
		}
		if err := scope.CheckDocument(ctx, row); err != nil {
			return nil, err
		}
	}
	params.KnowledgeBaseIDs = groupIDs
	if len(filterIDs) > 0 {
		params.KnowledgeIDs = append([]string(nil), filterIDs...)
	} else {
		params.KnowledgeIDs = nil
	}
	groupCtx := types.WithExecutionTenant(ctx, tenantID)
	// Group formation already proved every member shares one resolved embedding
	// identity and tenant (or is an isolated single-KB group); avoid resolving
	// the same model keys a second time inside hybridSearchCandidates.
	if len(groupIDs) > 1 {
		groupCtx = context.WithValue(groupCtx, webScopedGroupValidatedKey{}, true)
	}
	if handled, results, err := s.exactRecoveryHybridSearch(groupCtx, primaryID, params); handled {
		if err == nil {
			return s.validateWebSearchResults(groupCtx, scope, results)
		}
		return results, err
	}
	var err error
	groupCtx, err = s.exactSearchContext(groupCtx, primaryID, params)
	if err != nil {
		return nil, err
	}
	if s.documentACL != nil && s.documentACL.enabled {
		if _, _, _, _, exact := types.ExactPublishedDocumentIdentity(groupCtx); !exact {
			return nil, access.ErrForbidden
		}
	}
	params.MatchCount = normalizedMatchCount(params.MatchCount)
	chunks, err := s.hybridSearchCandidates(groupCtx, primaryID, params)
	if err != nil || len(chunks) == 0 {
		return nil, err
	}
	results, err := s.processSearchResultsSelected(groupCtx, chunks, params.MatchCount,
		params.SkipContextEnrichment, nil, searchSelection(params))
	if err != nil {
		return nil, err
	}
	if _, err := types.CheckExactPublishedDocumentRead(groupCtx); err != nil {
		return nil, err
	}
	return s.validateWebSearchResults(groupCtx, scope, results)
}

// prevalidateWebSearchDocuments validates current per-KB document selections
// and client-named documents before any model metadata or retrieval call. It
// returns each active branch's exact document filter; inactive branches have no
// model or retrieval work and are absent from active.
func (s *knowledgeBaseService) prevalidateWebSearchDocuments(
	ctx context.Context,
	scope *access.WebKnowledgeReadScope,
	loaded map[string]*types.KnowledgeBase,
	targetIDs []string,
	requestedDocs []string,
) (map[string][]string, map[string]bool, error) {
	selections := make(map[string]access.WebDocumentSelection, len(targetIDs))
	for _, id := range targetIDs {
		kb := loaded[id]
		if kb == nil {
			return nil, nil, access.ErrForbidden
		}
		selection, err := scope.Documents(ctx, id, kb.TenantID)
		if err != nil {
			return nil, nil, err
		}
		selections[id] = selection
	}

	filters := make(map[string][]string, len(targetIDs))
	active := make(map[string]bool, len(targetIDs))
	if len(requestedDocs) > 0 {
		byKB := make(map[string][]string, len(targetIDs))
		for _, documentID := range requestedDocs {
			actualKB, err := s.validateWebSearchDocument(ctx, scope, loaded, documentID, "")
			if err != nil {
				return nil, nil, err
			}
			byKB[actualKB] = append(byKB[actualKB], documentID)
		}
		for _, id := range targetIDs {
			docs := byKB[id]
			if len(docs) == 0 {
				// An explicit document selection names no document for this KB:
				// skip it instead of widening to selected or whole-KB search.
				continue
			}
			filters[id] = uniqueNonEmptyStrings(docs)
			active[id] = true
		}
		return filters, active, nil
	}

	for _, id := range targetIDs {
		selection := selections[id]
		switch selection.Mode {
		case access.WebDocumentsNone:
			continue
		case access.WebDocumentsSelected:
			docs := uniqueNonEmptyStrings(selection.IDs)
			if len(docs) == 0 {
				continue
			}
			for _, documentID := range docs {
				if _, err := s.validateWebSearchDocument(ctx, scope, loaded, documentID, id); err != nil {
					return nil, nil, err
				}
			}
			filters[id] = docs
			active[id] = true
		case access.WebDocumentsInherit:
			active[id] = true
		default:
			return nil, nil, access.ErrForbidden
		}
	}
	return filters, active, nil
}

// validateWebSearchDocument proves the document row is live and in the
// requested KB set. expectedKBID pins a branch's server-side selection to that
// exact KB; an empty expectedKBID resolves the document's actual owner KB so
// explicit cross-KB selections can be split authoritatively.
func (s *knowledgeBaseService) validateWebSearchDocument(
	ctx context.Context,
	scope *access.WebKnowledgeReadScope,
	loaded map[string]*types.KnowledgeBase,
	documentID string,
	expectedKBID string,
) (string, error) {
	if documentID == "" || s.kgRepo == nil {
		return "", access.ErrForbidden
	}
	row, err := s.kgRepo.GetKnowledgeByIDOnly(ctx, documentID)
	if err != nil || row == nil || row.ID != documentID || row.KnowledgeBaseID == "" || row.TenantID == 0 {
		return "", access.ErrForbidden
	}
	kb, ok := loaded[row.KnowledgeBaseID]
	if !ok || kb == nil || kb.ID != row.KnowledgeBaseID || kb.TenantID != row.TenantID {
		return "", access.ErrForbidden
	}
	if expectedKBID != "" && row.KnowledgeBaseID != expectedKBID {
		return "", access.ErrForbidden
	}
	if err := scope.CheckDocument(ctx, row); err != nil {
		return "", err
	}
	return row.KnowledgeBaseID, nil
}

func (s *knowledgeBaseService) constrainWebSearch(ctx context.Context, scope *access.WebKnowledgeReadScope,
	id string, params types.SearchParams,
) (context.Context, types.SearchParams, bool, error) {
	kb, err := s.GetKnowledgeBaseByIDOnly(ctx, id)
	if err != nil || kb == nil {
		return nil, params, false, access.ErrForbidden
	}
	selection, err := scope.Documents(ctx, id, kb.TenantID)
	if err != nil {
		return nil, params, false, err
	}
	if selection.Mode == access.WebDocumentsNone {
		return ctx, params, true, nil
	}
	if selection.Mode == access.WebDocumentsSelected {
		if len(params.KnowledgeIDs) == 0 {
			params.KnowledgeIDs = append([]string(nil), selection.IDs...)
		} else {
			params.KnowledgeIDs = intersectStrings(params.KnowledgeIDs, selection.IDs)
		}
		if len(params.KnowledgeIDs) == 0 {
			return ctx, params, true, nil
		}
	}
	for _, documentID := range params.KnowledgeIDs {
		row, err := s.kgRepo.GetKnowledgeByIDOnly(ctx, documentID)
		if err != nil || row == nil || row.KnowledgeBaseID != id || row.TenantID != kb.TenantID {
			return nil, params, false, access.ErrForbidden
		}
		if err := scope.CheckDocument(ctx, row); err != nil {
			return nil, params, false, err
		}
	}
	params.KnowledgeBaseIDs = []string{id}
	return types.WithExecutionTenant(ctx, kb.TenantID), params, false, nil
}

// Recheck every source before evidence leaves retrieval. Derived/merged bodies
// without a provable source closure are withheld as a unit.
func (s *knowledgeBaseService) validateWebSearchResults(ctx context.Context, scope *access.WebKnowledgeReadScope,
	results []*types.SearchResult,
) ([]*types.SearchResult, error) {
	var validate func(*types.SearchResult) error
	origins := map[string]map[string]string{}
	validate = func(result *types.SearchResult) error {
		if result == nil || result.KnowledgeID == "" || result.KnowledgeBaseID == "" {
			return access.ErrForbidden
		}
		row, err := s.kgRepo.GetKnowledgeByIDOnly(ctx, result.KnowledgeID)
		if err != nil {
			return err
		}
		if row == nil || row.KnowledgeBaseID != result.KnowledgeBaseID {
			return access.ErrForbidden
		}
		if err := scope.CheckDocument(ctx, row); err != nil {
			return err
		}
		origin := origins[row.KnowledgeBaseID]
		if origin == nil {
			origin, err = scope.SourceMetadata(ctx, row.KnowledgeBaseID)
			if err != nil {
				return err
			}
			origins[row.KnowledgeBaseID] = origin
		}
		metadata := make(map[string]string, len(result.Metadata)+len(origin))
		for key, value := range result.Metadata {
			metadata[key] = value
		}
		for key, value := range origin {
			metadata[key] = value
		}
		result.Metadata = metadata
		for _, child := range result.CitationSources {
			if err := validate(child); err != nil {
				return err
			}
		}
		return nil
	}
	out := make([]*types.SearchResult, 0, len(results))
	for _, result := range results {
		if err := validate(result); err != nil {
			return nil, err
		}
		out = append(out, result)
	}
	if err := scope.ValidateOutput(ctx); err != nil {
		return nil, err
	}
	return out, nil
}
