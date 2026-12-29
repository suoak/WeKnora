package service

import (
	"context"
	"slices"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
)

// Authorization partitions do not introduce new fusion lists. Restore the
// original store/model/index/retriever unit before score normalization or RRF.
// resolveStoreGroups requires one embedding-model identity before grouping.
func retrieveStoreGroup(ctx context.Context, group *storeGroup) ([]*types.RetrieveResult, error) {
	params := paramsWithTopK(group)
	if _, strict, err := access.WebKnowledgeReadScopeFromContext(ctx); !strict {
		return group.Engine.Retrieve(ctx, params)
	} else if err != nil {
		return nil, err
	}
	type unitKey struct {
		retriever types.RetrieverType
		index     string
	}
	var order []unitKey
	units := make(map[unitKey][]types.RetrieveParams)
	for _, p := range params {
		key := unitKey{p.RetrieverType, p.KnowledgeType}
		if _, found := units[key]; !found {
			order = append(order, key)
		}
		units[key] = append(units[key], p)
	}
	var all []*types.RetrieveResult
	for _, key := range order {
		// Every branch still has exactly one KB and receives its live guard.
		results, err := group.Engine.Retrieve(ctx, units[key])
		if err != nil {
			return nil, err
		}
		type resultKey struct {
			engine    types.RetrieverEngineType
			retriever types.RetrieverType
		}
		var resultOrder []resultKey
		merged := make(map[resultKey]*types.RetrieveResult)
		for _, result := range results {
			if result == nil {
				return nil, access.ErrDocumentFilterDenied
			}
			if result.Error != nil {
				return nil, result.Error
			}
			k := resultKey{result.RetrieverEngineType, result.RetrieverType}
			if merged[k] == nil {
				merged[k] = &types.RetrieveResult{RetrieverEngineType: k.engine, RetrieverType: k.retriever}
				resultOrder = append(resultOrder, k)
			}
			merged[k].Results = append(merged[k].Results, result.Results...)
		}
		for _, k := range resultOrder {
			result := merged[k]
			// Preserve the original row budget, including duplicate candidates.
			// Deduplication belongs to the existing downstream fusion step.
			slices.SortFunc(result.Results, sortByScoreDesc)
			if group.TopK > 0 && len(result.Results) > group.TopK {
				result.Results = result.Results[:group.TopK]
			}
			all = append(all, result)
		}
	}
	return all, nil
}
