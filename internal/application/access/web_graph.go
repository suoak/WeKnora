package access

import (
	"context"
	"slices"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// SearchWebKnowledgeGraph narrows document namespaces before graph lookup and
// proves the full chunk/source closure of each returned node. GraphRelation has
// no source provenance in the current schema; such edges and GraphData.Text
// cannot be certified and are withheld from strict Web evidence.
func SearchWebKnowledgeGraph(ctx context.Context, graph interfaces.RetrieveGraphRepository,
	chunks interfaces.ChunkRepository, namespace types.NameSpace, terms []string,
) (*types.GraphData, error) {
	scope, strict, err := extractWebKnowledgeReadScope(ctx)
	if !strict {
		return graph.SearchNode(ctx, namespace, terms)
	}
	if err != nil {
		return nil, err
	}
	use, err := scope.beginWebScopeUse()
	if err != nil {
		return nil, err
	}
	defer use.finish()
	if err := scope.workspaces.Revalidate(ctx); err != nil {
		return nil, err
	}
	if graph == nil || chunks == nil {
		return nil, ErrForbidden
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	select {
	case scope.graphSlots <- struct{}{}:
		defer func() { <-scope.graphSlots }()
	case <-ctx.Done():
		scope.RecordCoverageFailure()
		return nil, ctx.Err()
	}
	owner := scope.knowledgeBaseTenantAdmitted(use, namespace.KnowledgeBase)
	selection, err := scope.documentsAdmitted(use, ctx, namespace.KnowledgeBase, owner)
	if err != nil {
		return nil, err
	}
	if selection.Mode == WebDocumentsNone {
		return &types.GraphData{}, nil
	}
	var documents []string
	if namespace.Knowledge != "" {
		if err := scope.checkSourceDocumentsAdmitted(use, ctx, namespace.KnowledgeBase, []string{namespace.Knowledge}); err != nil {
			return nil, err
		}
		documents = []string{namespace.Knowledge}
	} else if selection.Mode == WebDocumentsSelected {
		documents = slices.Clone(selection.IDs)
	} else {
		documents = []string{""} // Existing inherited whole-KB rule.
	}
	if len(documents) > 256 {
		scope.RecordCoverageFailure()
		return nil, ErrWebKnowledgeCoverageIncomplete
	}
	var nodes []*types.GraphNode
	for _, document := range documents {
		if document != "" {
			if err := scope.checkSourceDocumentsAdmitted(use, ctx, namespace.KnowledgeBase, []string{document}); err != nil {
				return nil, err
			}
		}
		part, err := graph.SearchNode(types.WithExecutionTenant(ctx, owner), types.NameSpace{
			KnowledgeBase: namespace.KnowledgeBase, Knowledge: document,
		}, terms)
		if err != nil {
			scope.RecordCoverageFailure()
			return nil, err
		}
		if part != nil {
			nodes = append(nodes, part.Node...)
		}
	}
	var ids []string
	for _, node := range nodes {
		if node != nil {
			ids = append(ids, node.Chunks...)
		}
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) > 10000 {
		scope.RecordCoverageFailure()
		return nil, ErrWebKnowledgeCoverageIncomplete
	}
	rows, err := chunks.ListChunksByIDOnly(ctx, ids)
	if err != nil {
		return nil, err
	}
	verified := map[string]bool{}
	for _, row := range rows {
		if row == nil || !row.IsEnabled || row.TenantID != owner || row.KnowledgeBaseID != namespace.KnowledgeBase ||
			namespace.Knowledge != "" && row.KnowledgeID != namespace.Knowledge {
			continue
		}
		if err := scope.checkSourceDocumentsAdmitted(use, ctx, namespace.KnowledgeBase, []string{row.KnowledgeID}); err != nil {
			return nil, err
		}
		verified[row.ID] = true
	}
	result := &types.GraphData{}
	for _, node := range nodes {
		if node == nil || len(node.Chunks) == 0 {
			continue
		}
		complete := true
		for _, id := range node.Chunks {
			if !verified[id] {
				complete = false
				break
			}
		}
		if complete {
			nodeCopy := *node
			nodeCopy.Chunks = slices.Clone(node.Chunks)
			nodeCopy.Attributes = slices.Clone(node.Attributes)
			result.Node = append(result.Node, &nodeCopy)
		}
	}
	if err := scope.validateOutputAdmitted(use, ctx); err != nil {
		return nil, err
	}
	return result, nil
}
