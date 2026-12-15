package service

import (
	"context"
	"fmt"
	"slices"

	"github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// ConfigureSessionWebKnowledgePolicy is a server-only decoration seam for
// future KB/document ACL implementations. Request JSON cannot select a policy.
func ConfigureSessionWebKnowledgePolicy(service interfaces.SessionService,
	policy access.WebKnowledgePolicy,
) interfaces.SessionService {
	if s, ok := service.(*sessionService); ok {
		s.webKnowledgePolicy = policy
	}
	return service
}

// prepareWebKnowledgeQA resolves an exact KB scope once per round. The caller,
// session, agent and chat-model contexts are never replaced with a KB owner.
// The handler attaches the workspace grant only for the authenticated Web
// entry point; absence preserves the complete preexisting API behavior.
func (s *sessionService) prepareWebKnowledgeQA(ctx context.Context, req *types.QARequest) (context.Context, error) {
	if req == nil {
		return nil, access.ErrForbidden
	}
	if req.KnowledgeScope != nil &&
		(!req.KnowledgeScopeAdmitted || ctx.Value(types.WebWorkspaceAccessContextKey) == nil) {
		return nil, access.ErrForbidden
	}
	if ctx.Value(types.WebWorkspaceAccessContextKey) == nil {
		return ctx, nil
	}
	ws, err := access.WebWorkspaceAccessFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if err := ws.Revalidate(ctx); err != nil {
		return nil, err
	}
	if req.KnowledgeScope != nil {
		normalized, err := req.KnowledgeScope.Normalize()
		if err != nil || normalized.Mode != ws.Mode() {
			return nil, access.ErrForbidden
		}
		requestedKBs, admittedKBs := slices.Clone(normalized.KnowledgeBaseIDs), ws.KnowledgeBaseFilter()
		slices.Sort(requestedKBs)
		slices.Sort(admittedKBs)
		if !slices.Equal(requestedKBs, admittedKBs) {
			return nil, access.ErrForbidden
		}
		if normalized.Mode == types.KnowledgeScopeModeSelected {
			requestedTenants, admittedTenants := slices.Clone(normalized.TenantIDs), ws.TenantIDs()
			slices.Sort(requestedTenants)
			slices.Sort(admittedTenants)
			if !slices.Equal(requestedTenants, admittedTenants) {
				return nil, access.ErrForbidden
			}
		}
	}
	if s.knowledgeBaseService == nil || s.knowledgeService == nil || req == nil || req.Session == nil {
		return nil, access.ErrForbidden
	}
	agent := req.CustomAgent
	if agent != nil && !types.IsBuiltinAgentID(agent.ID) && agent.TenantID != ws.Caller().TenantID &&
		!ws.AllowsTenant(agent.TenantID) {
		return nil, access.ErrForbidden
	}
	compatible := func(kb *types.KnowledgeBase) bool {
		if agent == nil {
			return true
		}
		if req.SharedAgentReadOnly && kb.TenantID != agent.TenantID {
			return false
		}
		switch agent.Config.KBSelectionMode {
		case "none":
			return false
		case "all":
			// Only built-in Web assistants adopt the new user-selected scope.
			// Custom/shared agents retain their original owner/config boundary.
			if !types.IsBuiltinAgentID(agent.ID) && kb.TenantID != agent.TenantID {
				return false
			}
		default:
			if !slices.Contains(agent.Config.KnowledgeBases, kb.ID) {
				return false
			}
		}
		return tools.KBSatisfiesAgentRequirements(kb.Capabilities(), agent.Config.AgentMode, agent.Config.AllowedTools)
	}
	candidates := map[string]*types.KnowledgeBase{}
	for _, tenant := range ws.TenantIDs() {
		if err := ws.Revalidate(ctx); err != nil {
			return nil, err
		}
		rows, err := s.knowledgeBaseService.ListKnowledgeBasesByTenantID(types.WithExecutionTenant(ctx, tenant), tenant)
		if err != nil {
			// A failed space is never silently omitted from an otherwise complete
			// answer. Admission fails before any external model sees evidence.
			return nil, fmt.Errorf("knowledge coverage unavailable: %w", err)
		}
		for _, kb := range rows {
			if kb == nil || kb.ID == "" || kb.TenantID != tenant || kb.DeletedAt.Valid || kb.IsTemporary ||
				kb.PrivateOwnerID != "" && kb.PrivateOwnerID != ws.Caller().UserID || !compatible(kb) {
				continue
			}
			if s.webKnowledgePolicy != nil {
				if err := s.webKnowledgePolicy.CheckKnowledgeBaseRead(ctx, ws.Caller(), kb); err != nil {
					// A denied KB is excluded, while an unavailable policy service
					// prevents a misleading partial answer.
					if err == access.ErrForbidden {
						continue
					}
					return nil, err
				}
			}
			candidates[kb.ID] = kb
		}
	}
	for _, id := range ws.KnowledgeBaseFilter() {
		if candidates[id] == nil {
			return nil, access.ErrForbidden
		}
	}
	for id := range candidates {
		if !ws.AllowsKnowledgeBaseFilter(id) {
			delete(candidates, id)
		}
	}
	selected := map[string]*types.KnowledgeBase{}
	for _, id := range req.KnowledgeBaseIDs {
		if candidates[id] == nil {
			return nil, access.ErrForbidden
		}
		selected[id] = candidates[id]
	}
	for _, tag := range req.TagScopes {
		if candidates[tag.KnowledgeBaseID] == nil || len(tag.TagIDs) == 0 {
			return nil, access.ErrForbidden
		}
		selected[tag.KnowledgeBaseID] = candidates[tag.KnowledgeBaseID]
	}
	var documents []*types.Knowledge
	for _, id := range req.KnowledgeIDs {
		row, err := s.knowledgeService.GetKnowledgeByIDOnly(ctx, id)
		if err != nil || row == nil || row.ID != id || candidates[row.KnowledgeBaseID] == nil ||
			candidates[row.KnowledgeBaseID].TenantID != row.TenantID {
			return nil, access.ErrForbidden
		}
		selected[row.KnowledgeBaseID] = candidates[row.KnowledgeBaseID]
		documents = append(documents, row)
	}
	if len(req.KnowledgeBaseIDs)+len(req.KnowledgeIDs)+len(req.TagScopes) == 0 &&
		(agent == nil || !agent.Config.RetrieveKBOnlyWhenMentioned) {
		selected = candidates
	}
	kbs := make([]*types.KnowledgeBase, 0, len(selected))
	for _, kb := range selected {
		kbs = append(kbs, kb)
	}
	readScope, err := access.NewWebKnowledgeReadScope(ctx, ws, kbs,
		s.knowledgeBaseService, s.webKnowledgePolicy, s.knowledgeService)
	if err != nil {
		return nil, err
	}
	scoped, err := readScope.Context(ctx)
	if err != nil {
		return nil, err
	}
	if req.BindKnowledgeEvidence != nil {
		req.BindKnowledgeEvidence(readScope.EvidenceSnapshot)
	}
	for _, document := range documents {
		if err := readScope.CheckDocument(scoped, document); err != nil {
			return nil, err
		}
	}
	// Legacy memory summaries do not carry a document source closure. They
	// cannot be replayed under a newly narrowed or revoked knowledge scope.
	return types.WithMemoryDisabled(scoped), nil
}

func (s *sessionService) buildWebSearchTargets(ctx context.Context, scope *access.WebKnowledgeReadScope,
	kbIDs, knowledgeIDs []string, tags []types.TagScope,
) (types.SearchTargets, error) {
	var targets types.SearchTargets
	allowedKBs := scope.KnowledgeBaseIDs()
	full := map[string]bool{}
	for _, id := range kbIDs {
		if !slices.Contains(allowedKBs, id) {
			return nil, access.ErrForbidden
		}
		full[id] = true
	}
	for _, tag := range tags {
		if !slices.Contains(allowedKBs, tag.KnowledgeBaseID) || len(tag.TagIDs) == 0 {
			return nil, access.ErrForbidden
		}
	}
	byKB := map[string][]string{}
	for _, id := range knowledgeIDs {
		k, err := s.knowledgeService.GetKnowledgeByIDOnly(ctx, id)
		if err != nil || k == nil {
			return nil, access.ErrForbidden
		}
		if err := scope.CheckDocument(ctx, k); err != nil {
			return nil, err
		}
		byKB[k.KnowledgeBaseID] = append(byKB[k.KnowledgeBaseID], id)
	}
	tagsByKB := mergeTagScopesByKB(tags)
	for _, id := range scope.KnowledgeBaseIDs() {
		kb, err := s.knowledgeBaseService.GetKnowledgeBaseByIDOnly(ctx, id)
		if err != nil || kb == nil {
			return nil, access.ErrForbidden
		}
		selection, err := scope.Documents(ctx, id, kb.TenantID)
		if err != nil {
			return nil, err
		}
		if selection.Mode == access.WebDocumentsNone {
			continue
		}
		docs := uniqueNonEmptyStrings(byKB[id])
		constrained := len(docs) > 0 || selection.Mode == access.WebDocumentsSelected
		whole := full[id] && len(tagsByKB[id]) == 0
		if selection.Mode == access.WebDocumentsSelected {
			if whole || len(docs) == 0 {
				docs = append([]string(nil), selection.IDs...)
			} else {
				docs = intersectStrings(docs, selection.IDs)
			}
			whole = false
		}
		if tagIDs := tagsByKB[id]; len(tagIDs) > 0 {
			tagDocs, err := s.knowledgeService.ListKnowledgeIDsByTagIDs(
				types.WithExecutionTenant(ctx, kb.TenantID), kb.TenantID, id, tagIDs)
			if err != nil {
				return nil, err
			}
			if constrained {
				docs = intersectStrings(docs, tagDocs)
			} else {
				docs = tagDocs
			}
			whole = false
		}
		if whole {
			targets = append(targets, &types.SearchTarget{
				Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: id, TenantID: kb.TenantID,
			})
		} else if len(docs) > 0 {
			targets = append(targets, &types.SearchTarget{
				Type: types.SearchTargetTypeKnowledge, KnowledgeBaseID: id,
				TenantID: kb.TenantID, KnowledgeIDs: uniqueNonEmptyStrings(docs),
				ScopeTagIDs: append([]string(nil), tagsByKB[id]...), DisableRecallThresholds: true,
			})
		}
	}
	return targets, nil
}
