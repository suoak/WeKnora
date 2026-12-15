package session

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/Tencent/WeKnora/internal/application/access"
	apperrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/types"
)

func steerKnowledgeScope(data map[string]interface{}) (*types.KnowledgeScope, error) {
	raw, exists := data["knowledge_scope"]
	if !exists || raw == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, access.ErrForbidden
	}
	var scope types.KnowledgeScope
	if json.Unmarshal(encoded, &scope) != nil {
		return nil, access.ErrForbidden
	}
	return scope.Normalize()
}

func knowledgeScopesEquivalent(left, right *types.KnowledgeScope) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	a, err := left.Normalize()
	if err != nil {
		return false
	}
	b, err := right.Normalize()
	if err != nil || a.Mode != b.Mode {
		return false
	}
	slices.Sort(a.TenantIDs)
	slices.Sort(b.TenantIDs)
	slices.Sort(a.KnowledgeBaseIDs)
	slices.Sort(b.KnowledgeBaseIDs)
	return slices.Equal(a.TenantIDs, b.TenantIDs) && slices.Equal(a.KnowledgeBaseIDs, b.KnowledgeBaseIDs)
}

func (h *Handler) admitSteerKnowledgeScope(ctx context.Context, session, assistant string,
	request *SteerMessageRequest, delivery string,
) error {
	// Old clients sending into a scoped turn inherit that turn's memo. They
	// cannot convert the running turn to the legacy authorization strategy.
	var current *types.KnowledgeScope
	if h.messageService != nil {
		message, err := h.messageService.GetMessage(ctx, session, assistant)
		if err != nil {
			return apperrors.NewServiceUnavailableError("knowledge scope is unavailable")
		}
		if message != nil {
			current = message.ExecutionContext.KnowledgeScope
		}
	}
	if request.KnowledgeScope == nil {
		request.KnowledgeScope = current.Clone()
	}
	if delivery == steerDeliveryInject && !knowledgeScopesEquivalent(current, request.KnowledgeScope) {
		return apperrors.NewConflictError("knowledge scope changes require a new turn")
	}
	if request.KnowledgeScope == nil {
		return nil
	}
	selectors := &CreateKnowledgeQARequest{KnowledgeScope: request.KnowledgeScope}
	kbs, _ := mergeKnowledgeTargets(nil, nil, request.MentionedItems)
	_, normalized, _, err := h.admitKnowledgeScope(ctx, selectors, kbs)
	if err == nil {
		request.KnowledgeScope = normalized
	}
	return err
}

func (h *Handler) refreshSteerKnowledgeScope(ctx context.Context, followUp *qaRequestContext,
	data map[string]interface{},
) error {
	scope, err := steerKnowledgeScope(data)
	if err != nil {
		return err
	}
	if scope == nil {
		scope = followUp.knowledgeScope.Clone()
	}
	if scope == nil {
		return nil
	}
	// Preserve identity and session/model ownership, but discard the previous
	// round's exact knowledge grant before resolving this independent round.
	base := context.WithValue(ctx, types.WebKnowledgeAccessContextKey, nil)
	base = context.WithValue(base, types.WebWorkspaceAccessContextKey, nil)
	selectors := &CreateKnowledgeQARequest{KnowledgeScope: scope}
	fresh, normalized, workspaces, err := h.admitKnowledgeScope(base, selectors, followUp.knowledgeBaseIDs)
	if err != nil {
		return err
	}
	if err := h.refreshScopedSteerAgent(fresh, workspaces, followUp); err != nil {
		return err
	}
	followUp.ctx = fresh
	followUp.knowledgeScope = normalized.Clone()
	followUp.knowledgeScopeAdmitted = true
	return nil
}

func (h *Handler) refreshScopedSteerAgent(ctx context.Context, workspaces *access.WebWorkspaceAccess,
	followUp *qaRequestContext,
) error {
	if followUp.customAgent == nil {
		return nil
	}
	var agent *types.CustomAgent
	var err error
	if followUp.sharedAgentReadOnly {
		if h.agentShareService == nil || workspaces == nil || h.webWorkspaceAccess == nil {
			return access.ErrForbidden
		}
		// The live current-space role is used only as an argument to the
		// existing share verifier; immutable Caller is never rewritten.
		members, lookupErr := h.webWorkspaceAccess.Members.ListByUser(ctx, workspaces.Caller().UserID)
		if lookupErr != nil {
			return lookupErr
		}
		var role types.TenantRole
		for _, member := range members {
			if member != nil && member.TenantID == workspaces.Caller().TenantID &&
				member.Status == types.TenantMemberStatusActive {
				role = member.Role
			}
		}
		if !role.IsValid() {
			return access.ErrForbidden
		}
		agent, err = h.agentShareService.GetSharedAgentForTenant(ctx, workspaces.Caller().TenantID,
			role, followUp.customAgent.ID, followUp.effectiveTenantID)
	} else {
		if h.customAgentService == nil {
			return access.ErrForbidden
		}
		agent, err = h.customAgentService.GetAgentByID(ctx, followUp.customAgent.ID)
	}
	if err != nil || agent == nil {
		return access.ErrForbidden
	}
	if err := validateScopedAgentOwner(workspaces, agent); err != nil {
		return err
	}
	followUp.customAgent = agent
	return nil
}
