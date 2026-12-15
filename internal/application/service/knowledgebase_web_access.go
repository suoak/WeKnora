package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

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

// Web searches split by authoritative KB owner and policy before reaching a
// driver. The caller and chat-model contexts stay attached to every branch.
func (s *knowledgeBaseService) searchWebKnowledgeBases(ctx context.Context, primaryID string,
	ids []string, params types.SearchParams,
) ([]*types.SearchResult, error) {
	// Bound authorization, identity resolution and retrieval with one deadline.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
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

	var mu sync.Mutex
	var wg sync.WaitGroup
	var firstErr error
	var results []*types.SearchResult
	semaphore := make(chan struct{}, 4)
	for _, id := range targetIDs {
		if !active[id] {
			continue
		}
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			select {
			case semaphore <- struct{}{}:
				defer func() { <-semaphore }()
			case <-ctx.Done():
				mu.Lock()
				if firstErr == nil {
					firstErr = ctx.Err()
				}
				mu.Unlock()
				return
			}
			branch := params
			branch.KnowledgeBaseIDs = []string{id}
			branch.KnowledgeIDs = append([]string(nil), documentFilters[id]...)
			if needsVector[id] {
				key := keys[id]
				cacheKey := "isolated:" + id
				kb := loaded[id]
				if shareableWebEmbeddingKey(key) {
					cacheKey = key
					kb = representative[key]
				}
				vector, err := cache.get(cacheKey, func() ([]float32, error) {
					return s.computeWebQueryEmbedding(ctx, kb, params.QueryText)
				})
				if err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					return
				}
				branch.QueryEmbedding = vector
			} else {
				branch.QueryEmbedding = nil
			}
			rows, err := s.HybridSearch(ctx, id, branch)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				return
			}
			for rank, row := range rows {
				if row != nil {
					resultCopy := *row
					resultCopy.Score = 1 / float64(60+rank+1)
					results = append(results, &resultCopy)
				}
			}
		}(id)
	}
	wg.Wait()
	if firstErr != nil {
		// Never present a failed authorized space as a complete empty search.
		return nil, fmt.Errorf("knowledge coverage incomplete: %w", firstErr)
	}
	// Recheck the combined closure after all branches finish, including empty
	// searches. Earlier successful branches may have outlived a permission change.
	if err := scope.ValidateOutput(ctx); err != nil {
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
