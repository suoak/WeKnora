package service

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
)

// Web searches split by authoritative KB owner and policy before reaching a
// driver. The caller and chat-model contexts stay attached to every branch.
func (s *knowledgeBaseService) searchWebKnowledgeBases(ctx context.Context, ids []string,
	params types.SearchParams,
) ([]*types.SearchResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	var firstErr error
	var results []*types.SearchResult
	semaphore := make(chan struct{}, 4)
	for _, id := range uniqueNonEmptyStrings(ids) {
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
					copy := *row
					copy.Score = 1 / float64(60+rank+1)
					results = append(results, &copy)
				}
			}
		}(id)
	}
	wg.Wait()
	if firstErr != nil {
		// Never present a failed authorized space as a complete empty search.
		return nil, fmt.Errorf("knowledge coverage incomplete: %w", firstErr)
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
