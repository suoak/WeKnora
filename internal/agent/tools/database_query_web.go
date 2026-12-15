package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
)

// SQL runs independently in each verified owner workspace. Aggregates retain
// their workspace identity rather than silently applying the session tenant to
// every KB. Exact current document IDs constrain every SQL body read.
func (t *DatabaseQueryTool) executeWeb(ctx context.Context, scope *access.WebKnowledgeReadScope,
	args json.RawMessage,
) (*types.ToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if t.db == nil {
		return nil, access.ErrForbidden
	}
	groups := map[uint64]types.SearchTargets{}
	for _, target := range t.searchTargets {
		if target == nil {
			continue
		}
		tenant := scope.KnowledgeBaseTenant(target.KnowledgeBaseID)
		if tenant == 0 || target.TenantID != 0 && tenant != target.TenantID {
			return nil, access.ErrForbidden
		}
		selection, err := scope.Documents(ctx, target.KnowledgeBaseID, tenant)
		if err != nil {
			return nil, err
		}
		if selection.Mode == access.WebDocumentsNone {
			continue
		}
		ids, tags := searchTargetScope(target)
		constrained := !searchTargetIsWholeKB(target)
		if selection.Mode == access.WebDocumentsSelected {
			if constrained && len(ids) > 0 {
				ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool {
					return !slices.Contains(selection.IDs, id)
				})
				if len(ids) == 0 {
					continue
				}
			} else {
				ids = slices.Clone(selection.IDs)
			}
			constrained = true
		}
		if constrained && len(ids) == 0 && len(tags) == 0 {
			continue
		}
		query := t.db.WithContext(ctx).Model(&types.Knowledge{}).Select("id").
			Where("tenant_id=? AND knowledge_base_id=?", tenant, target.KnowledgeBaseID).
			Where("parse_status <> ? AND (enable_status IS NULL OR enable_status <> ?)",
				types.ParseStatusDeleting, "disabled")
		if len(ids) > 0 {
			query = query.Where("id IN ?", ids)
		}
		if len(tags) > 0 {
			query = query.Where("EXISTS (SELECT 1 FROM knowledge_tag_relations AS ktr "+
				"WHERE ktr.knowledge_id=knowledges.id AND ktr.tag_id IN ?)", tags)
		}
		var documents []string
		if err := query.Order("id").Limit(10001).Pluck("id", &documents).Error; err != nil {
			scope.RecordCoverageFailure()
			return nil, err
		}
		if len(documents) > 10000 {
			scope.RecordCoverageFailure()
			return nil, access.ErrWebKnowledgeCoverageIncomplete
		}
		if len(documents) == 0 {
			continue // DENY_ALL is never an empty whole-KB SQL scope.
		}
		if err := scope.CheckSourceDocuments(ctx, target.KnowledgeBaseID, documents); err != nil {
			return nil, err
		}
		groups[tenant] = append(groups[tenant], &types.SearchTarget{
			Type: types.SearchTargetTypeKnowledge, TenantID: tenant,
			KnowledgeBaseID: target.KnowledgeBaseID, KnowledgeIDs: documents,
		})
	}
	owners := make([]uint64, 0, len(groups))
	for owner := range groups {
		owners = append(owners, owner)
	}
	slices.Sort(owners)
	var output strings.Builder
	var results []map[string]interface{}
	for _, owner := range owners {
		if err := scope.ValidateOutput(ctx); err != nil {
			return nil, err
		}
		branch := *t
		branch.searchTargets = groups[owner]
		result, err := branch.execute(types.WithExecutionTenant(ctx, owner), args)
		if err != nil || result == nil || !result.Success {
			scope.RecordCoverageFailure()
			return nil, access.ErrWebKnowledgeCoverageIncomplete
		}
		fmt.Fprintf(&output, "Workspace %d:\n%s\n", owner, result.Output)
		results = append(results, map[string]interface{}{"tenant_id": owner, "result": result.Data})
	}
	if err := scope.ValidateOutput(ctx); err != nil {
		return nil, err
	}
	if len(owners) == 0 {
		output.WriteString("No accessible documents match the selected knowledge scope.")
	}
	return &types.ToolResult{
		Success: true, Output: output.String(),
		Data: map[string]interface{}{"workspace_results": results, "display_type": "database_query"},
	}, nil
}
