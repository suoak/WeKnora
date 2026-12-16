package session

import (
	"context"
	stderrors "errors"
	"net/http"
	"os"
	"strings"

	"github.com/Tencent/WeKnora/internal/application/access"
	apperrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
)

// scopedRetrievalWired is a server-only rollout gate, read once at startup.
// It defaults off while final acceptance is pending. An isolated test app can
// enable the integrated pipeline without changing authentication or source
// policy. Request fields and headers can never select this gate.
var scopedRetrievalWired = webKnowledgeScopeRolloutEnabled(os.Getenv("KNOWHUB_WEB_KNOWLEDGE_SCOPE_ENABLED"))

func webKnowledgeScopeRolloutEnabled(value string) bool {
	return strings.EqualFold(strings.TrimSpace(value), "true")
}

// knowledgeScopeCatalogKB is the catalog projection of one knowledge base.
// It carries display/filter metadata only — no storage credentials, source
// configuration or document contents.
type knowledgeScopeCatalogKB struct {
	ID               string                 `json:"id"`
	Name             string                 `json:"name"`
	Type             string                 `json:"type"`
	TenantID         uint64                 `json:"tenant_id"`
	IndexingStrategy types.IndexingStrategy `json:"indexing_strategy"`
	Capabilities     types.KBCapabilities   `json:"capabilities"`
}

// knowledgeScopeCatalogWorkspace is one authorized workspace and the
// knowledge bases the caller may currently select inside it.
type knowledgeScopeCatalogWorkspace struct {
	TenantID       uint64                    `json:"tenant_id"`
	TenantName     string                    `json:"tenant_name"`
	KnowledgeBases []knowledgeScopeCatalogKB `json:"knowledge_bases"`
}

// admitKnowledgeScope resolves and validates an explicitly requested
// cross-workspace KnowledgeScope for a Web QA request.
//
// A nil scope is the legacy path and returns the context unchanged without
// touching the resolver, so every existing behavior (org shares, shared
// agents, IM/Embed/MCP callers) stays byte-identical. A non-nil scope is
// validated, resolved against live memberships, attached to the returned
// context, and every explicitly requested knowledge base is checked against
// the resolved workspaces so a forged ID fails before any model call.
func (h *Handler) admitKnowledgeScope(
	ctx context.Context,
	request *CreateKnowledgeQARequest,
	kbIDs []string,
) (context.Context, *types.KnowledgeScope, *access.WebWorkspaceAccess, error) {
	if request.KnowledgeScope == nil {
		return ctx, nil, nil, nil
	}

	normalized, err := request.KnowledgeScope.Normalize()
	if err != nil {
		return nil, nil, nil, apperrors.NewBadRequestError("invalid knowledge scope")
	}
	request.KnowledgeScope = normalized

	if h.webWorkspaceAccess == nil {
		logger.Error(ctx, "knowledge scope requested but no Web workspace resolver is configured")
		return nil, nil, nil, apperrors.NewInternalServerError("knowledge scope is unavailable")
	}

	wsAccess, err := h.webWorkspaceAccess.Resolve(ctx, normalized)
	if err != nil {
		return nil, nil, nil, mapKnowledgeScopeError(ctx, err)
	}
	attached, err := wsAccess.Context(ctx)
	if err != nil {
		return nil, nil, nil, mapKnowledgeScopeError(ctx, err)
	}

	if err := h.validateScopedKnowledgeTargets(attached, wsAccess, kbIDs); err != nil {
		return nil, nil, nil, err
	}
	return attached, normalized, wsAccess, nil
}

// validateScopedKnowledgeTargets fails closed when any explicitly requested
// knowledge base is missing, temporary, outside the resolved workspaces, or a
// private KB owned by someone else. Retrieval still re-checks each KB and its
// documents; this only rejects forged IDs before model calls.
func (h *Handler) validateScopedKnowledgeTargets(
	ctx context.Context,
	wsAccess *access.WebWorkspaceAccess,
	kbIDs []string,
) error {
	ids := dedupRequestStrings(append(wsAccess.KnowledgeBaseFilter(), kbIDs...))
	if len(ids) == 0 {
		return nil
	}
	if h.knowledgebaseService == nil {
		logger.Error(ctx, "knowledge scope requested but no knowledge base service is configured")
		return apperrors.NewInternalServerError("knowledge scope is unavailable")
	}

	kbs, err := h.knowledgebaseService.GetKnowledgeBasesByIDsOnly(ctx, ids)
	if err != nil {
		logger.ErrorWithFields(ctx, err, map[string]interface{}{"knowledge_base_ids": len(ids)})
		return apperrors.NewInternalServerError("knowledge scope is unavailable")
	}
	found := make(map[string]*types.KnowledgeBase, len(kbs))
	for _, kb := range kbs {
		if kb != nil {
			found[kb.ID] = kb
		}
	}

	caller := wsAccess.Caller()
	for _, id := range ids {
		kb := found[id]
		// A private KB of another user is removed by the read guard, so it also
		// lands here as not found rather than disclosing its owner.
		if kb == nil || kb.IsTemporary {
			return apperrors.NewBadRequestError("invalid knowledge scope")
		}
		if !wsAccess.AllowsTenant(kb.TenantID) {
			return apperrors.NewForbiddenError("knowledge scope is not permitted")
		}
		if kb.PrivateOwnerID != "" && kb.PrivateOwnerID != caller.UserID {
			return apperrors.NewForbiddenError("knowledge scope is not permitted")
		}
	}
	return nil
}

// mapKnowledgeScopeError maps access resolution failures onto opaque HTTP
// errors. Only the category leaves the server; the underlying reason is logged.
func mapKnowledgeScopeError(ctx context.Context, err error) error {
	switch {
	case stderrors.Is(err, types.ErrInvalidKnowledgeScope), stderrors.Is(err, types.ErrNilKnowledgeScope):
		return apperrors.NewBadRequestError("invalid knowledge scope")
	case stderrors.Is(err, access.ErrUnauthorized):
		return apperrors.NewUnauthorizedError("unauthorized")
	case stderrors.Is(err, access.ErrForbidden):
		return apperrors.NewForbiddenError("knowledge scope is not permitted")
	default:
		logger.ErrorWithFields(ctx, err, nil)
		return apperrors.NewInternalServerError("knowledge scope is unavailable")
	}
}

// KnowledgeScopeCatalog godoc
// @Summary      跨空间知识库目录
// @Description  返回当前 Web 用户以活跃成员身份加入的空间及其可选知识库；不包含非成员空间、组织分享或私有他人知识库
// @Tags         会话
// @Accept       json
// @Produce      json
// @Success      200  {object}  map[string]interface{}  "可访问空间与知识库"
// @Failure      401  {object}  errors.AppError         "未认证"
// @Failure      403  {object}  errors.AppError         "非 Web 用户或无权访问"
// @Security     Bearer
// @Router       /sessions/knowledge-scope/catalog [get]
func (h *Handler) KnowledgeScopeCatalog(c *gin.Context) {
	ctx := c.Request.Context()

	// The catalog is a direct Web-user surface. API keys, embed channels and
	// other service principals have their own KB enumeration paths and must
	// never receive cross-workspace membership metadata here.
	principal, ok := types.PrincipalFromContext(ctx)
	if !ok {
		_ = c.Error(apperrors.NewUnauthorizedError("unauthorized"))
		return
	}
	if principal.Type != types.PrincipalWebUser {
		_ = c.Error(apperrors.NewForbiddenError("knowledge scope is not permitted"))
		return
	}
	// Rollout-off keeps legacy single-workspace behavior. Return an explicit,
	// empty capability answer without touching resolver, tenant or KB metadata
	// so disabled deployments never enumerate cross-workspace state and do not
	// depend on those services being healthy for ordinary Web requests.
	if !scopedRetrievalWired {
		c.JSON(http.StatusOK, gin.H{
			"success": true,
			"data": gin.H{
				"workspaces":               []knowledgeScopeCatalogWorkspace{},
				"scoped_retrieval_enabled": false,
			},
		})
		return
	}
	if h.webWorkspaceAccess == nil {
		_ = c.Error(apperrors.NewInternalServerError("knowledge scope is unavailable"))
		return
	}

	scope := &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces}
	wsAccess, err := h.webWorkspaceAccess.Resolve(ctx, scope)
	if err != nil {
		_ = c.Error(mapKnowledgeScopeError(ctx, err))
		return
	}
	scopedCtx, err := wsAccess.Context(ctx)
	if err != nil {
		_ = c.Error(mapKnowledgeScopeError(ctx, err))
		return
	}

	grants := wsAccess.Workspaces()
	tenantIDs := make([]uint64, 0, len(grants))
	for _, grant := range grants {
		tenantIDs = append(tenantIDs, grant.TenantID())
	}
	tenants, err := h.tenantService.GetTenantsByIDs(scopedCtx, tenantIDs)
	if err != nil {
		logger.ErrorWithFields(scopedCtx, err, nil)
		_ = c.Error(apperrors.NewInternalServerError("knowledge scope is unavailable"))
		return
	}

	caller := wsAccess.Caller()
	workspaces := make([]knowledgeScopeCatalogWorkspace, 0, len(grants))
	for _, grant := range grants {
		tenantID := grant.TenantID()
		tenant := tenants[tenantID]
		if tenant == nil || tenant.ID != tenantID {
			// A workspace that vanished between resolution and enumeration is
			// skipped rather than advertised.
			continue
		}

		// Per-workspace execution scope: repository reads run against the
		// workspace that owns them while the authenticated Caller stays the
		// original Web user, so private-KB and source guards still see it.
		listCtx := types.WithExecutionTenant(scopedCtx, tenantID)
		kbs, err := h.knowledgebaseService.ListKnowledgeBasesByTenantID(listCtx, tenantID)
		if err != nil {
			logger.ErrorWithFields(scopedCtx, err, map[string]interface{}{"tenant_id": tenantID})
			_ = c.Error(apperrors.NewInternalServerError("knowledge scope is unavailable"))
			return
		}

		entries := make([]knowledgeScopeCatalogKB, 0, len(kbs))
		for _, kb := range kbs {
			if kb == nil || kb.TenantID != tenantID || kb.IsTemporary {
				continue
			}
			// A private KB is selectable only by its persisted owner.
			if kb.PrivateOwnerID != "" && kb.PrivateOwnerID != caller.UserID {
				continue
			}
			kb.EnsureDefaults()
			entries = append(entries, knowledgeScopeCatalogKB{
				ID:               kb.ID,
				Name:             kb.Name,
				Type:             kb.Type,
				TenantID:         kb.TenantID,
				IndexingStrategy: kb.IndexingStrategy,
				Capabilities:     kb.Capabilities(),
			})
		}

		workspaces = append(workspaces, knowledgeScopeCatalogWorkspace{
			TenantID:       tenantID,
			TenantName:     tenant.Name,
			KnowledgeBases: entries,
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": gin.H{
			"workspaces":               workspaces,
			"scoped_retrieval_enabled": scopedRetrievalWired,
		},
	})
}
