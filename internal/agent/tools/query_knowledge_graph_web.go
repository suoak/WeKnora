package tools

import (
	"context"
	"slices"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
)

func (t *QueryKnowledgeGraphTool) searchGraphInTargets(ctx context.Context, kb string,
	terms []string,
) (*types.GraphData, error) {
	scope, strict, err := access.WebKnowledgeReadScopeFromContext(ctx)
	if strict {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	if !strict || !t.scopeEnforced || searchTargetsCoverWholeKB(t.searchTargets, kb) {
		return access.SearchWebKnowledgeGraph(ctx, t.graphRepo, t.chunkRepo, types.NameSpace{KnowledgeBase: kb}, terms)
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, target := range t.searchTargets {
		if target == nil || target.KnowledgeBaseID != kb {
			continue
		}
		documents, tags := searchTargetScope(target)
		if len(tags) > 0 {
			if t.scopeKnowledgeService == nil {
				return nil, access.ErrForbidden
			}
			tagged, err := t.scopeKnowledgeService.ListKnowledgeIDsByTagIDs(
				ctx, scope.KnowledgeBaseTenant(kb), kb, tags)
			if err != nil {
				return nil, err
			}
			if len(documents) > 0 {
				documents = slices.DeleteFunc(slices.Clone(documents), func(id string) bool {
					return !slices.Contains(tagged, id)
				})
			} else {
				documents = tagged
			}
		}
		ids = append(ids, documents...)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) > 256 {
		scope.RecordCoverageFailure()
		return nil, access.ErrWebKnowledgeCoverageIncomplete
	}
	result := &types.GraphData{}
	for _, id := range ids {
		part, err := access.SearchWebKnowledgeGraph(ctx, t.graphRepo, t.chunkRepo,
			types.NameSpace{KnowledgeBase: kb, Knowledge: id}, terms)
		if err != nil {
			return nil, err
		}
		if part != nil {
			result.Node = append(result.Node, part.Node...)
		}
	}
	return result, nil
}
