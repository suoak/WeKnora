package handler

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	stderrors "errors"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	apprepo "github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
)

type userMCPKBRequest struct {
	KnowledgeBaseID string                   `json:"knowledge_base_id"`
	SourceType      types.APIKeyKBSourceType `json:"source_type"`
	KBShareID       *string                  `json:"kb_share_id"`
}
type userMCPTenantScopeRequest struct {
	TenantID       uint64                  `json:"tenant_id"`
	KBScopeMode    types.APIKeyKBScopeMode `json:"kb_scope_mode"`
	KnowledgeBases []userMCPKBRequest      `json:"knowledge_bases"`
}
type userMCPKeyRequest struct {
	FullAccess       *bool    `json:"full_access"`
	TenantID         *uint64  `json:"tenant_id"`
	KnowledgeBaseIDs []string `json:"knowledge_base_ids"`
	IdentityOnly     *bool    `json:"identity_only"`
	// Ordinary creation keeps historical builtin defaults; preserve_capabilities
	// persists an exact set (used by reconnect). Updates never add capabilities.
	PersonalScopeMode    string                      `json:"personal_scope_mode"`
	Name                 string                      `json:"name"`
	ClientType           types.MCPClientType         `json:"client_type"`
	Capabilities         []string                    `json:"capabilities"`
	PreserveCapabilities bool                        `json:"preserve_capabilities"`
	ExpiresAt            *int64                      `json:"expires_at_unix"`
	NeverExpires         bool                        `json:"never_expires"`
	TenantScopes         []userMCPTenantScopeRequest `json:"tenant_scopes"`
}

type userMCPKeyPatchRequest struct {
	PersonalScopeMode *string                      `json:"personal_scope_mode"`
	FullAccess        *bool                        `json:"full_access"`
	TenantID          *uint64                      `json:"tenant_id"`
	KnowledgeBaseIDs  []string                     `json:"knowledge_base_ids"`
	IdentityOnly      *bool                        `json:"identity_only"`
	Name              *string                      `json:"name"`
	ClientType        *types.MCPClientType         `json:"client_type"`
	Capabilities      *[]string                    `json:"capabilities"`
	ExpiresAt         *int64                       `json:"expires_at_unix"`
	NeverExpires      *bool                        `json:"never_expires"`
	TenantScopes      *[]userMCPTenantScopeRequest `json:"tenant_scopes"`
}

type userMCPRotateRequest struct {
	IdentityOnly *bool  `json:"identity_only"`
	ExpiresAt    *int64 `json:"expires_at_unix"`
	NeverExpires *bool  `json:"never_expires"`
}

type userMCPAPIResponse[T any] struct {
	IdentityOnlySupported bool   `json:"identity_only_supported"`
	Success               bool   `json:"success"`
	Data                  T      `json:"data"`
	MCPPublicURL          string `json:"mcp_public_url"`
}

type userMCPCreateAPIResponse struct {
	Success bool  `json:"success"`
	Data    gin.H `json:"data"`
}

func (h *TenantHandler) userMCPKeyService() (interfaces.UserMCPAPIKeyService, bool) {
	s, ok := h.apiKeyService.(interfaces.UserMCPAPIKeyService)
	return s, ok
}

func personalIdentityKeyHTTPError(c *gin.Context, err error) bool {
	if stderrors.Is(err, types.ErrPersonalIdentityUnsupported) {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"code": "BUSINESS_DATA_UNSUPPORTED"})
		return true
	}
	if stderrors.Is(err, types.ErrPersonalIdentityUnavailable) {
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"code": "INTERNAL_SERVER_ERROR"})
		return true
	}
	return false
}

func (h *TenantHandler) validateUserMCPScopes(c *gin.Context, userID string, input []userMCPTenantScopeRequest) ([]types.APIKeyTenantScope, error) {
	if len(input) == 0 {
		return nil, errors.NewValidationError("at least one workspace is required")
	}
	if h.memberService == nil || h.service == nil || h.kbService == nil {
		return nil, errors.NewInternalServerError("workspace service unavailable")
	}
	seen := map[uint64]bool{}
	out := make([]types.APIKeyTenantScope, 0, len(input))
	for _, in := range input {
		if in.TenantID == 0 || seen[in.TenantID] {
			return nil, errors.NewValidationError("workspace scopes must be unique")
		}
		seen[in.TenantID] = true
		m, err := h.memberService.GetMembership(c.Request.Context(), userID, in.TenantID)
		if err != nil || m == nil || m.DeletedAt.Valid || m.Status != types.TenantMemberStatusActive {
			return nil, errors.NewForbiddenError("workspace is not an active membership")
		}
		t, err := h.service.GetTenantByID(c.Request.Context(), in.TenantID)
		if err != nil || t == nil || t.DeletedAt.Valid || !strings.EqualFold(strings.TrimSpace(t.Status), "active") {
			return nil, errors.NewForbiddenError("workspace is not active")
		}
		if in.KBScopeMode != types.APIKeyKBScopeAll && in.KBScopeMode != types.APIKeyKBScopeSelected {
			return nil, errors.NewValidationError("kb_scope_mode must be all or selected")
		}
		if in.KBScopeMode == types.APIKeyKBScopeSelected && len(in.KnowledgeBases) == 0 {
			return nil, errors.NewValidationError("selected scope requires knowledge bases")
		}
		if in.KBScopeMode == types.APIKeyKBScopeAll && len(in.KnowledgeBases) != 0 {
			return nil, errors.NewValidationError("all scope must not include knowledge bases")
		}
		s := types.APIKeyTenantScope{TenantID: in.TenantID, KBScopeMode: in.KBScopeMode}
		seenKBs := map[string]bool{}
		for _, requested := range in.KnowledgeBases {
			identity := string(requested.SourceType) + ":" + strings.TrimSpace(requested.KnowledgeBaseID)
			if seenKBs[identity] {
				return nil, errors.NewValidationError("knowledge base scopes must be unique")
			}
			seenKBs[identity] = true
			kb, err := h.kbService.GetKnowledgeBaseByIDOnly(c.Request.Context(), strings.TrimSpace(requested.KnowledgeBaseID))
			if err != nil || kb == nil {
				return nil, errors.NewValidationError("knowledge base not found")
			}
			row := types.APIKeyKnowledgeBaseScope{TenantID: in.TenantID, KnowledgeBaseID: kb.ID, SourceType: requested.SourceType, KBShareID: requested.KBShareID}
			if requested.SourceType == types.APIKeyKBSourceOwned {
				if kb.TenantID != in.TenantID || requested.KBShareID != nil {
					return nil, errors.NewValidationError("invalid owned knowledge base scope")
				}
			} else if requested.SourceType == types.APIKeyKBSourceShared {
				if requested.KBShareID == nil || h.kbShareService == nil {
					return nil, errors.NewValidationError("shared knowledge base requires share id")
				}
				share, e := h.kbShareService.GetShare(c.Request.Context(), *requested.KBShareID)
				if e != nil || share == nil || share.KnowledgeBaseID != kb.ID {
					return nil, errors.NewValidationError("invalid knowledge base share")
				}
				available, e := h.kbShareService.ListSharedKnowledgeBases(c.Request.Context(), in.TenantID, m.Role)
				exactShareAllowed := false
				for _, item := range available {
					if item != nil && item.ShareID == *requested.KBShareID && item.KnowledgeBase != nil && item.KnowledgeBase.ID == kb.ID {
						exactShareAllowed = true
						break
					}
				}
				if e != nil || !exactShareAllowed {
					return nil, errors.NewForbiddenError("shared knowledge base is not accessible")
				}
			} else {
				return nil, errors.NewValidationError("source_type must be owned or shared")
			}
			s.KnowledgeBases = append(s.KnowledgeBases, row)
		}
		out = append(out, s)
	}
	return out, nil
}

func userMCPExpiry(req userMCPKeyRequest) (*time.Time, error) {
	if req.NeverExpires && req.ExpiresAt != nil {
		return nil, errors.NewValidationError("never_expires and expires_at_unix are mutually exclusive")
	}
	if req.NeverExpires {
		return nil, nil
	}
	if req.ExpiresAt == nil {
		// New personal credentials are unlimited unless the user chooses a date.
		// PATCH and rotate keep their existing explicit change/preserve contract.
		return nil, nil
	}
	v := time.Unix(*req.ExpiresAt, 0).UTC()
	if !v.After(time.Now().UTC()) {
		return nil, errors.NewValidationError("expires_at_unix must be in the future")
	}
	return &v, nil
}

func userMCPExpiryChange(expiresAt *int64, neverExpires *bool) (bool, *time.Time, error) {
	if neverExpires != nil && *neverExpires && expiresAt != nil {
		return false, nil, errors.NewValidationError("never_expires and expires_at_unix are mutually exclusive")
	}
	if neverExpires != nil && *neverExpires {
		return true, nil, nil
	}
	if expiresAt != nil {
		v := time.Unix(*expiresAt, 0).UTC()
		if !v.After(time.Now().UTC()) {
			return false, nil, errors.NewValidationError("expires_at_unix must be in the future")
		}
		return true, &v, nil
	}
	if neverExpires != nil {
		return false, nil, errors.NewValidationError("never_expires=false requires expires_at_unix")
	}
	return false, nil, nil
}

func (h *TenantHandler) mcpPublicURL() string {
	if h.config == nil {
		return ""
	}
	return h.config.MCPPublicURL
}

func (h *TenantHandler) userMCPCollectionResponse(data []gin.H) userMCPAPIResponse[[]gin.H] {
	support, ok := h.apiKeyService.(interface{ SupportsPersonalIdentityKeys() bool })
	return userMCPAPIResponse[[]gin.H]{
		Success: true, Data: data, MCPPublicURL: h.mcpPublicURL(),
		IdentityOnlySupported: ok && support.SupportsPersonalIdentityKeys(),
	}
}

func (h *TenantHandler) userMCPCreateResponse(k *types.TenantAPIKey, token string) userMCPCreateAPIResponse {
	data := userMCPResponse(k)
	data["credential"] = userMCPResponse(k)
	data["token"] = token
	data["mcp_public_url"] = h.mcpPublicURL()
	return userMCPCreateAPIResponse{Success: true, Data: data}
}

func userMCPResponse(k *types.TenantAPIKey) gin.H {
	capabilities, scopes := k.Capabilities, k.TenantScopes
	if k.IdentityOnly {
		capabilities, scopes = types.StringArray{}, []types.APIKeyTenantScope{}
	}
	status := "active"
	if k.RevokedAt != nil {
		status = "revoked"
	} else if k.ExpiresAt != nil && !k.ExpiresAt.After(time.Now().UTC()) {
		status = "expired"
	}
	return gin.H{
		"identity_only": k.IdentityOnly,
		"id":            k.ID, "scope_type": k.ScopeType, "name": k.Name,
		"client_type": types.NormalizeMCPClientType(k.ClientType), "status": status,
		"token_hint": k.TokenHint, "capabilities": capabilities,
		"secret_available":    k.APIKeyEncrypted && k.APIKey != "" && status == "active",
		"personal_scope_mode": k.PersonalScopeMode,
		"tenant_scopes":       scopes, "last_used_at": k.LastUsedAt,
		"expires_at": k.ExpiresAt, "revoked_at": k.RevokedAt,
		"created_at": k.CreatedAt, "updated_at": k.UpdatedAt,
	}
}

func (h *TenantHandler) auditUserMCPKey(c *gin.Context, action types.AuditAction, userID string, key *types.TenantAPIKey, scopes []types.APIKeyTenantScope) {
	if h.auditService == nil {
		return
	}
	details := userMCPAuditDetails(key, scopes)
	for _, scope := range scopes {
		_ = h.auditService.Log(c.Request.Context(), &types.AuditLog{
			TenantID:      scope.TenantID,
			ActorUserID:   userID,
			Action:        action,
			ScopeType:     "api_key",
			ScopeID:       strconv.FormatUint(key.ID, 10),
			TargetType:    "user_mcp_key",
			TargetID:      strconv.FormatUint(key.ID, 10),
			RequestPath:   c.Request.URL.Path,
			RequestMethod: c.Request.Method,
			Outcome:       types.AuditOutcomeSuccess,
			Details:       details,
		})
	}
}

func userMCPAuditDetails(key *types.TenantAPIKey, scopes []types.APIKeyTenantScope) types.JSON {
	tenantIDs := make([]uint64, 0, len(scopes))
	kbIDs := make([]string, 0)
	for _, scope := range scopes {
		tenantIDs = append(tenantIDs, scope.TenantID)
		for _, kb := range scope.KnowledgeBases {
			kbIDs = append(kbIDs, kb.KnowledgeBaseID)
		}
	}
	details, _ := json.Marshal(gin.H{
		"credential_id": key.ID, "key_name": key.Name,
		"personal_scope_mode": key.PersonalScopeMode,
		"client_type":         types.NormalizeMCPClientType(key.ClientType), "token_hint": key.TokenHint,
		"tenant_ids": tenantIDs, "knowledge_base_ids": kbIDs, "capabilities": key.Capabilities,
	})
	return types.JSON(details)
}

func validateUserMCPClientType(clientType types.MCPClientType) error {
	raw := strings.ToLower(strings.TrimSpace(string(clientType)))
	if raw == "" {
		return nil
	}
	normalized := types.NormalizeMCPClientType(clientType)
	if normalized == types.MCPClientGeneric && raw != string(types.MCPClientGeneric) {
		return errors.NewValidationError("unsupported client_type")
	}
	return nil
}

func findUserMCPKey(rows []*types.TenantAPIKey, id uint64) *types.TenantAPIKey {
	for _, row := range rows {
		if row != nil && row.ID == id {
			return row
		}
	}
	return nil
}

func (h *TenantHandler) ListUserMCPAPIKeys(c *gin.Context) {
	uid := c.GetString(types.UserIDContextKey.String())
	svc, ok := h.userMCPKeyService()
	if !ok {
		c.Error(errors.NewInternalServerError("MCP API key service unavailable"))
		return
	}
	rows, e := svc.ListUserMCPAPIKeys(c.Request.Context(), uid)
	if e != nil {
		if personalIdentityKeyHTTPError(c, e) {
			return
		}
		c.Error(errors.NewInternalServerError(e.Error()))
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, k := range rows {
		data = append(data, userMCPResponse(k))
	}
	c.JSON(http.StatusOK, h.userMCPCollectionResponse(data))
}

func (h *TenantHandler) GetUserMCPAPIKey(c *gin.Context) {
	id, e := strconv.ParseUint(c.Param("id"), 10, 64)
	if e != nil {
		c.Error(errors.NewValidationError("invalid key id"))
		return
	}
	svc, ok := h.userMCPKeyService()
	if !ok {
		c.Error(errors.NewInternalServerError("MCP API key service unavailable"))
		return
	}
	row, e := svc.GetUserMCPAPIKey(c.Request.Context(), c.GetString(types.UserIDContextKey.String()), id)
	if e != nil {
		if personalIdentityKeyHTTPError(c, e) {
			return
		}
		c.Error(errors.NewNotFoundError("MCP API key not found"))
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": h.personalContentDetails(c, row)})
}

// Reveal is separate from metadata listing. The owner must authenticate with
// their current KnowHub user session; a personal/machine Key cannot reveal keys.
func (h *TenantHandler) RevealUserMCPAPIKey(c *gin.Context) {
	c.Header("Cache-Control", "no-store, private")
	c.Header("Pragma", "no-cache")
	if _, machine := types.TenantAPIKeyScopeFromContext(c.Request.Context()); machine {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	uid := c.GetString(types.UserIDContextKey.String())
	if uid == "" || h.userService == nil {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	user, err := h.userService.GetUserByID(c.Request.Context(), uid)
	if err != nil || user == nil || !user.IsActive {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	svc, ok := h.userMCPKeyService()
	if !ok {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	key, err := svc.GetUserMCPAPIKey(c.Request.Context(), uid, id)
	if personalIdentityKeyHTTPError(c, err) {
		return
	}
	if err != nil || key == nil || !key.IsUserMCP() || key.OwnerUserID == nil || *key.OwnerUserID != uid {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	if key.RevokedAt != nil || key.ExpiresAt != nil && !key.ExpiresAt.After(time.Now().UTC()) {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	if !key.APIKeyEncrypted || key.APIKey == "" {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "此历史凭证未保存可恢复的 Secret，请主动轮换；如服务未配置加密保存，请联系管理员。"})
		return
	}
	hash := sha256.Sum256([]byte(key.APIKey))
	if hex.EncodeToString(hash[:]) != key.KeyHash {
		c.AbortWithStatus(http.StatusConflict)
		return
	}
	if len(key.TenantScopes) == 0 {
		auditor, ok := svc.(interfaces.UserMCPAPIKeyAccessAuditor)
		if !ok || auditor.CommitUserMCPKeyAccess(c.Request.Context(), uid, id,
			key.KeyHash, types.AuditActionUserMCPKeyRevealed) != nil {
			c.AbortWithStatus(http.StatusServiceUnavailable)
			return
		}
	} else {
		h.auditUserMCPKey(c, types.AuditActionUserMCPKeyRevealed, uid, key, key.TenantScopes)
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{"token": key.APIKey}})
}

func (h *TenantHandler) CreateUserMCPAPIKey(c *gin.Context) {
	var req userMCPKeyRequest
	if e := c.ShouldBindJSON(&req); e != nil {
		c.Error(errors.NewValidationError("invalid request").WithDetails(e.Error()))
		return
	}
	uid := c.GetString(types.UserIDContextKey.String())
	if e := validateUserMCPClientType(req.ClientType); e != nil {
		c.Error(e)
		return
	}
	identityOnly := req.IdentityOnly != nil && *req.IdentityOnly
	if !identityOnly && c.GetUint64(types.TenantIDContextKey.String()) == 0 &&
		types.CallerFromContext(c.Request.Context()).TenantID == 0 {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"code": "TENANT_REQUIRED"})
		return
	}
	var scopes []types.APIKeyTenantScope
	var e error
	if identityOnly {
		if len(req.Capabilities) != 0 || len(req.TenantScopes) != 0 ||
			(req.FullAccess != nil && *req.FullAccess) || req.TenantID != nil || len(req.KnowledgeBaseIDs) != 0 ||
			(req.PersonalScopeMode != "" && req.PersonalScopeMode != "fixed") {
			_ = c.Error(errors.NewValidationError("identity-only MCP key cannot carry knowledge authorization"))
			return
		}
		scopes = []types.APIKeyTenantScope{}
	} else {
		scopes, e = h.validateUserMCPScopes(c, uid, req.TenantScopes)
	}
	if e != nil {
		c.Error(e)
		return
	}
	exp, e := userMCPExpiry(req)
	if e != nil {
		c.Error(e)
		return
	}
	result, e := h.apiKeyService.CreateAPIKey(c.Request.Context(), interfaces.TenantAPIKeyCreateRequest{
		IdentityOnly:      identityOnly,
		PersonalScopeMode: req.PersonalScopeMode, ScopeType: types.APIKeyScopeUserMCP,
		OwnerUserID: uid, Name: req.Name, ClientType: req.ClientType,
		Capabilities: req.Capabilities, PreserveCapabilities: req.PreserveCapabilities,
		ExpiresAt: exp, TenantScopes: scopes,
	})
	if e != nil {
		if personalIdentityKeyHTTPError(c, e) {
			return
		}
		c.Error(errors.NewValidationError(e.Error()))
		return
	}
	h.auditUserMCPKey(c, types.AuditActionUserMCPKeyCreated, uid, result.APIKey, result.APIKey.TenantScopes)
	c.JSON(http.StatusCreated, h.userMCPCreateResponse(result.APIKey, result.Token))
}

func (h *TenantHandler) UpdateUserMCPAPIKey(c *gin.Context) {
	id, e := strconv.ParseUint(c.Param("id"), 10, 64)
	if e != nil {
		c.Error(errors.NewValidationError("invalid key id"))
		return
	}
	var req userMCPKeyRequest
	if e = c.ShouldBindJSON(&req); e != nil {
		c.Error(errors.NewValidationError("invalid request"))
		return
	}
	uid := c.GetString(types.UserIDContextKey.String())
	if e := validateUserMCPClientType(req.ClientType); e != nil {
		c.Error(e)
		return
	}
	svc, ok := h.userMCPKeyService()
	if !ok {
		c.Error(errors.NewInternalServerError("MCP API key service unavailable"))
		return
	}
	oldRows, e := svc.ListUserMCPAPIKeys(c.Request.Context(), uid)
	if e != nil {
		if !personalIdentityKeyHTTPError(c, e) {
			_ = c.Error(errors.NewInternalServerError("MCP API key service unavailable"))
		}
		return
	}
	oldKey := findUserMCPKey(oldRows, id)
	if oldKey == nil {
		_ = c.Error(errors.NewNotFoundError("MCP API key not found"))
		return
	}
	if req.IdentityOnly != nil && *req.IdentityOnly != oldKey.IdentityOnly {
		_ = c.Error(errors.NewValidationError("credential issuance category is immutable"))
		return
	}
	clientType := req.ClientType
	capabilities := req.Capabilities
	if oldKey != nil {
		if strings.TrimSpace(string(clientType)) == "" {
			clientType = oldKey.ClientType
		}
		if capabilities == nil {
			capabilities = append([]string(nil), oldKey.Capabilities...)
		}
	}
	if req.PersonalScopeMode != "" {
		c.Error(errors.NewValidationError("personal scope mode is immutable; create an explicit new key"))
		return
	}

	var scopes []types.APIKeyTenantScope
	if oldKey.IdentityOnly {
		if len(capabilities) != 0 || len(req.TenantScopes) != 0 ||
			(req.FullAccess != nil && *req.FullAccess) || req.TenantID != nil || len(req.KnowledgeBaseIDs) != 0 {
			_ = c.Error(errors.NewValidationError("identity-only MCP key cannot carry knowledge authorization"))
			return
		}
		scopes = []types.APIKeyTenantScope{}
	} else {
		scopes, e = h.validateUserMCPScopes(c, uid, req.TenantScopes)
	}
	if e != nil {
		c.Error(e)
		return
	}
	exp, e := userMCPExpiry(req)
	if e != nil {
		c.Error(e)
		return
	}
	row, e := svc.ReplaceUserMCPAPIKey(c.Request.Context(), uid, &types.TenantAPIKey{
		IdentityOnly: oldKey.IdentityOnly,
		KeyHash:      oldKey.KeyHash, UpdatedAt: oldKey.UpdatedAt,
		ID: id, Name: strings.TrimSpace(req.Name), ClientType: clientType,
		Capabilities: capabilities, ExpiresAt: exp, TenantScopes: scopes,
	})
	if e != nil {
		if personalIdentityKeyHTTPError(c, e) {
			return
		}
		if oldKey == nil || stderrors.Is(e, apprepo.ErrTenantAPIKeyNotFound) {
			_ = c.Error(errors.NewNotFoundError("MCP API key not found"))
		} else {
			_ = c.Error(errors.NewValidationError(e.Error()))
		}
		return
	}
	auditScopes := append([]types.APIKeyTenantScope{}, scopes...)
	if oldKey != nil {
		seen := map[uint64]bool{}
		for _, scope := range auditScopes {
			seen[scope.TenantID] = true
		}
		for _, scope := range oldKey.TenantScopes {
			if !seen[scope.TenantID] {
				auditScopes = append(auditScopes, scope)
			}
		}
	}
	h.auditUserMCPKey(c, types.AuditActionUserMCPKeyUpdated, uid, row, auditScopes)
	if oldKey != nil && !sameUserMCPScopes(oldKey.TenantScopes, row.TenantScopes) {
		h.auditUserMCPKey(c, types.AuditActionUserMCPKeyScopeChanged, uid, row, auditScopes)
	}
	if oldKey != nil && strings.Join(oldKey.Capabilities, ",") != strings.Join(row.Capabilities, ",") {
		h.auditUserMCPKey(c, types.AuditActionUserMCPKeyCapabilitiesChanged, uid, row, auditScopes)
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": userMCPResponse(row)})
}

func (h *TenantHandler) PatchUserMCPAPIKey(c *gin.Context) {
	id, e := strconv.ParseUint(c.Param("id"), 10, 64)
	if e != nil {
		c.Error(errors.NewValidationError("invalid key id"))
		return
	}
	var req userMCPKeyPatchRequest
	if e = c.ShouldBindJSON(&req); e != nil {
		c.Error(errors.NewValidationError("invalid request"))
		return
	}
	uid := c.GetString(types.UserIDContextKey.String())
	svc, ok := h.userMCPKeyService()
	if !ok {
		c.Error(errors.NewInternalServerError("MCP API key service unavailable"))
		return
	}
	oldKey, e := svc.GetUserMCPAPIKey(c.Request.Context(), uid, id)
	if personalIdentityKeyHTTPError(c, e) {
		return
	}
	if e != nil || oldKey == nil || oldKey.RevokedAt != nil {
		c.Error(errors.NewNotFoundError("MCP API key not found"))
		return
	}
	if req.IdentityOnly != nil && *req.IdentityOnly != oldKey.IdentityOnly {
		_ = c.Error(errors.NewValidationError("credential issuance category is immutable"))
		return
	}
	updated := &types.TenantAPIKey{
		IdentityOnly: oldKey.IdentityOnly,
		KeyHash:      oldKey.KeyHash, UpdatedAt: oldKey.UpdatedAt,
		ID: id, Name: oldKey.Name, ClientType: oldKey.ClientType,
		Capabilities: append(types.StringArray(nil), oldKey.Capabilities...),
		ExpiresAt:    oldKey.ExpiresAt, TenantScopes: oldKey.TenantScopes,
	}
	if req.PersonalScopeMode != nil || (oldKey.IdentityOnly &&
		((req.FullAccess != nil && *req.FullAccess) || req.TenantID != nil || len(req.KnowledgeBaseIDs) != 0)) {
		_ = c.Error(errors.NewValidationError("credential issuance category or authorization is immutable"))
		return
	}
	if req.Name != nil {
		updated.Name = strings.TrimSpace(*req.Name)
	}
	if req.ClientType != nil {
		if e = validateUserMCPClientType(*req.ClientType); e != nil {
			c.Error(e)
			return
		}
		updated.ClientType = *req.ClientType
	}
	if req.Capabilities != nil {
		updated.Capabilities = append(types.StringArray(nil), (*req.Capabilities)...)
	}
	if req.TenantScopes != nil {
		if oldKey.IdentityOnly {
			if len(*req.TenantScopes) != 0 {
				_ = c.Error(errors.NewValidationError("identity-only MCP key cannot carry knowledge authorization"))
				return
			}
			updated.TenantScopes = []types.APIKeyTenantScope{}
		} else {
			updated.TenantScopes, e = h.validateUserMCPScopes(c, uid, *req.TenantScopes)
		}
		if e != nil {
			c.Error(e)
			return
		}
	}
	if req.NeverExpires != nil || req.ExpiresAt != nil {
		_, updated.ExpiresAt, e = userMCPExpiryChange(req.ExpiresAt, req.NeverExpires)
		if e != nil {
			c.Error(e)
			return
		}
	}
	row, e := svc.ReplaceUserMCPAPIKey(c.Request.Context(), uid, updated)
	if e != nil {
		if personalIdentityKeyHTTPError(c, e) {
			return
		}
		c.Error(errors.NewValidationError(e.Error()))
		return
	}
	auditScopes := mergeUserMCPAuditScopes(oldKey.TenantScopes, row.TenantScopes)
	h.auditUserMCPKey(c, types.AuditActionUserMCPKeyUpdated, uid, row, auditScopes)
	if !sameUserMCPScopes(oldKey.TenantScopes, row.TenantScopes) {
		h.auditUserMCPKey(c, types.AuditActionUserMCPKeyScopeChanged, uid, row, auditScopes)
	}
	if strings.Join(oldKey.Capabilities, ",") != strings.Join(row.Capabilities, ",") {
		h.auditUserMCPKey(c, types.AuditActionUserMCPKeyCapabilitiesChanged, uid, row, auditScopes)
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": userMCPResponse(row)})
}

func (h *TenantHandler) RevokeUserMCPAPIKey(c *gin.Context) {
	id, e := strconv.ParseUint(c.Param("id"), 10, 64)
	if e != nil {
		c.Error(errors.NewValidationError("invalid key id"))
		return
	}
	uid := c.GetString(types.UserIDContextKey.String())
	svc, ok := h.userMCPKeyService()
	if !ok {
		c.Error(errors.NewInternalServerError("MCP API key service unavailable"))
		return
	}
	rows, _ := svc.ListUserMCPAPIKeys(c.Request.Context(), uid)
	key := findUserMCPKey(rows, id)
	if e = svc.RevokeUserMCPAPIKey(c.Request.Context(), uid, id); e != nil {
		if personalIdentityKeyHTTPError(c, e) {
			return
		}
		c.Error(errors.NewNotFoundError("MCP API key not found"))
		return
	}
	if key != nil {
		h.auditUserMCPKey(c, types.AuditActionUserMCPKeyRevoked, uid, key, key.TenantScopes)
	}
	c.JSON(http.StatusOK, gin.H{"success": true})
}

func (h *TenantHandler) RotateUserMCPAPIKey(c *gin.Context) {
	id, e := strconv.ParseUint(c.Param("id"), 10, 64)
	if e != nil {
		c.Error(errors.NewValidationError("invalid key id"))
		return
	}
	var req userMCPRotateRequest
	if e = c.ShouldBindJSON(&req); e != nil && e != io.EOF {
		c.Error(errors.NewValidationError("invalid request"))
		return
	}
	expirySpecified, exp, e := userMCPExpiryChange(req.ExpiresAt, req.NeverExpires)
	if e != nil {
		c.Error(e)
		return
	}
	uid := c.GetString(types.UserIDContextKey.String())
	svc, ok := h.userMCPKeyService()
	if !ok {
		c.Error(errors.NewInternalServerError("MCP API key service unavailable"))
		return
	}
	result, e := svc.RotateUserMCPAPIKey(c.Request.Context(), uid, id, interfaces.UserMCPAPIKeyRotateRequest{
		IdentityOnly:    req.IdentityOnly,
		ExpirySpecified: expirySpecified,
		ExpiresAt:       exp,
	})
	if e != nil {
		if personalIdentityKeyHTTPError(c, e) {
			return
		}
		if stderrors.Is(e, apprepo.ErrTenantAPIKeyNotFound) {
			c.Error(errors.NewNotFoundError("MCP API key not found or changed concurrently"))
		} else {
			c.Error(errors.NewValidationError(e.Error()))
		}
		return
	}
	h.auditUserMCPKey(c, types.AuditActionUserMCPKeyRotated, uid, result.APIKey, result.APIKey.TenantScopes)
	c.JSON(http.StatusOK, h.userMCPCreateResponse(result.APIKey, result.Token))
}

func sameUserMCPScopes(a, b []types.APIKeyTenantScope) bool {
	return strings.Join(userMCPscopeSignature(a), "|") == strings.Join(userMCPscopeSignature(b), "|")
}

func userMCPscopeSignature(scopes []types.APIKeyTenantScope) []string {
	out := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		parts := make([]string, 0, len(scope.KnowledgeBases))
		for _, kb := range scope.KnowledgeBases {
			shareID := ""
			if kb.KBShareID != nil {
				shareID = *kb.KBShareID
			}
			parts = append(parts, string(kb.SourceType)+":"+kb.KnowledgeBaseID+":"+shareID)
		}
		sort.Strings(parts)
		out = append(out, strconv.FormatUint(scope.TenantID, 10)+":"+string(scope.KBScopeMode)+":"+strings.Join(parts, ","))
	}
	sort.Strings(out)
	return out
}

func mergeUserMCPAuditScopes(a, b []types.APIKeyTenantScope) []types.APIKeyTenantScope {
	out := append([]types.APIKeyTenantScope{}, b...)
	seen := map[uint64]bool{}
	for _, scope := range out {
		seen[scope.TenantID] = true
	}
	for _, scope := range a {
		if !seen[scope.TenantID] {
			out = append(out, scope)
		}
	}
	return out
}

func (h *TenantHandler) UserMCPAPIKeyScopeOptions(c *gin.Context) {
	uid := c.GetString(types.UserIDContextKey.String())
	if h.memberService == nil || h.service == nil || h.kbService == nil {
		_ = c.Error(errors.NewInternalServerError("workspace service unavailable"))
		return
	}
	members, e := h.memberService.ListByUser(c.Request.Context(), uid)
	if e != nil {
		c.Error(errors.NewInternalServerError(e.Error()))
		return
	}
	items := make([]gin.H, 0, len(members))
	for _, m := range members {
		if m == nil || m.TenantID == 0 || m.DeletedAt.Valid || m.Status != types.TenantMemberStatusActive {
			continue
		}
		t, e := h.service.GetTenantByID(c.Request.Context(), m.TenantID)
		if e != nil || t == nil || t.DeletedAt.Valid || !strings.EqualFold(strings.TrimSpace(t.Status), "active") {
			continue
		}
		owned, ownedErr := h.kbService.ListKnowledgeBasesByTenantID(c.Request.Context(), m.TenantID)
		if ownedErr != nil {
			logger.ErrorWithFields(c.Request.Context(), ownedErr, map[string]interface{}{
				"tenant_id": m.TenantID,
				"operation": "list_user_mcp_scope_owned_knowledge_bases",
			})
			c.Error(errors.NewInternalServerError("failed to load workspace knowledge bases"))
			return
		}
		shared := []*types.SharedKnowledgeBaseInfo{}
		if h.kbShareService != nil {
			shared, e = h.kbShareService.ListSharedKnowledgeBases(c.Request.Context(), m.TenantID, m.Role)
			if e != nil {
				logger.ErrorWithFields(c.Request.Context(), e, map[string]interface{}{
					"tenant_id": m.TenantID,
					"operation": "list_user_mcp_scope_shared_knowledge_bases",
				})
				c.Error(errors.NewInternalServerError("failed to load shared knowledge bases"))
				return
			}
		}
		sharedSpaces := map[string]gin.H{}
		for _, item := range shared {
			if item == nil {
				continue
			}
			group, ok := sharedSpaces[item.OrganizationID]
			if !ok {
				group = gin.H{"organization_id": item.OrganizationID, "organization_name": item.OrgName, "knowledge_bases": []*types.SharedKnowledgeBaseInfo{}}
			}
			group["knowledge_bases"] = append(group["knowledge_bases"].([]*types.SharedKnowledgeBaseInfo), item)
			sharedSpaces[item.OrganizationID] = group
		}
		items = append(items, gin.H{"tenant_id": m.TenantID, "tenant_name": t.Name, "role": m.Role, "owned_knowledge_bases": owned, "shared_knowledge_bases": shared, "shared_spaces": sharedSpaces})
	}
	c.JSON(http.StatusOK, h.userMCPCollectionResponse(items))
}
