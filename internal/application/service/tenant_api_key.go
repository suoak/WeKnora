package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

	apprepo "github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/Tencent/WeKnora/internal/utils"
)

// apiKeyLastUsedMinInterval bounds how often we persist last_used_at per key.
// The UI only needs minute-level freshness; throttling avoids a DB write on
// every authenticated request under high QPS.
const apiKeyLastUsedMinInterval = time.Minute

type tenantAPIKeyService struct {
	repo          interfaces.TenantAPIKeyRepository
	lastUsedTouch sync.Map // key ID (uint64) -> time.Time of last persisted touch
}

func NewTenantAPIKeyService(repo interfaces.TenantAPIKeyRepository) interfaces.TenantAPIKeyService {
	return &tenantAPIKeyService{repo: repo}
}

// SupportsPersonalIdentityKeys exposes only the PostgreSQL issuance capability.
func (s *tenantAPIKeyService) SupportsPersonalIdentityKeys() bool {
	support, ok := s.repo.(interface{ SupportsPersonalIdentityKeys() bool })
	return ok && support.SupportsPersonalIdentityKeys()
}

func (s *tenantAPIKeyService) CreateAPIKey(
	ctx context.Context, req interfaces.TenantAPIKeyCreateRequest,
) (*interfaces.TenantAPIKeyCreateResult, error) {
	scopeType := types.NormalizeAPIKeyScopeType(req.ScopeType)
	if req.IdentityOnly {
		principal, ok := types.PrincipalFromContext(ctx)
		_, machine := types.TenantAPIKeyScopeFromContext(ctx)
		support, supported := s.repo.(interface{ SupportsPersonalIdentityKeys() bool })
		if !supported || !support.SupportsPersonalIdentityKeys() {
			return nil, types.ErrPersonalIdentityUnsupported
		}
		if !ok || machine || principal.Type != types.PrincipalWebUser || principal.ID != req.OwnerUserID {
			return nil, errors.New("identity-only MCP keys require an owner session")
		}
		if scopeType != types.APIKeyScopeUserMCP || req.TenantID != 0 || req.FullAccess ||
			len(req.Capabilities) != 0 || len(req.KnowledgeBaseIDs) != 0 || len(req.TenantScopes) != 0 ||
			(req.PersonalScopeMode != "" && req.PersonalScopeMode != "fixed") {
			return nil, errors.New("identity-only MCP key cannot carry knowledge authorization")
		}
		if req.ExpiresAt != nil && !req.ExpiresAt.After(time.Now().UTC()) {
			return nil, errors.New("expires_at must be in the future")
		}
	}
	mode := req.PersonalScopeMode
	if mode == "" {
		mode = "fixed"
	}
	if mode != "fixed" && mode != "dynamic_all" {
		return nil, errors.New("invalid personal scope mode")
	}
	if mode == "dynamic_all" && (scopeType != types.APIKeyScopeUserMCP || req.FullAccess) {
		return nil, errors.New("dynamic scope requires a real personal key without FullAccess")
	}
	if mode == "dynamic_all" {
		for _, scope := range req.TenantScopes {
			if scope.KBScopeMode != types.APIKeyKBScopeAll || len(scope.KnowledgeBases) > 0 {
				return nil, errors.New("dynamic all cannot contain a selected KB restriction")
			}
		}
	}

	if scopeType == types.APIKeyScopeTenant && req.TenantID == 0 {
		return nil, errors.New("tenant_id is required")
	}
	if scopeType == types.APIKeyScopePlatform && req.FullAccess {
		return nil, errors.New("platform API keys require explicit capabilities")
	}
	if scopeType == types.APIKeyScopeUserMCP && (strings.TrimSpace(req.OwnerUserID) == "" ||
		(!req.IdentityOnly && len(req.TenantScopes) == 0)) {
		return nil, errors.New("user_mcp keys require owner and tenant scopes")
	}
	capabilities := types.NormalizeAPIKeyCapabilities(types.StringArray(req.Capabilities))
	var err error
	if scopeType != types.APIKeyScopeUserMCP {
		for _, capability := range capabilities {
			if types.APIKeyCapability(capability) == types.APIKeyCapabilityDeleteContent {
				return nil, errors.New("delete_content requires a personal user_mcp key")
			}
		}
	}
	if scopeType == types.APIKeyScopeUserMCP && !req.IdentityOnly {
		// Personal capabilities are fixed below HTTP so every client gets the
		// same bounded tools. Actual content writes still require live KB grants.
		req.FullAccess = false
		req.KnowledgeBaseIDs = nil
		// Reconnect creates a new credential from an existing revoked grant:
		// preserve its exact capability set instead of re-adding builtin
		// defaults. Omitted (nil) capabilities keep historical creation
		// defaults; an explicit empty set fails validation.
		preserveExact := req.PreserveCapabilities && req.Capabilities != nil
		capabilities, err = normalizeUserMCPCapabilities(req.Capabilities, !preserveExact)
		if err != nil {
			return nil, err
		}
	}
	if scopeType == types.APIKeyScopePlatform && len(capabilities) == 0 {
		return nil, errors.New("platform API keys require at least one capability")
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return nil, errors.New("name is required")
	}
	clientType, err := normalizeMCPClientTypeStrict(req.ClientType)
	if err != nil {
		return nil, err
	}
	token, err := generateTenantAPIKeyToken()
	if err != nil {
		return nil, err
	}
	expiresAt := req.ExpiresAt
	if expiresAt != nil {
		utc := expiresAt.UTC()
		expiresAt = &utc
	}
	var tenantID *uint64
	if scopeType == types.APIKeyScopeTenant {
		tenantID = &req.TenantID
	}
	var ownerUserID *string
	if scopeType == types.APIKeyScopeUserMCP {
		v := strings.TrimSpace(req.OwnerUserID)
		ownerUserID = &v
	}
	key := &types.TenantAPIKey{
		IdentityOnly:         req.IdentityOnly,
		PersonalScopeMode:    mode,
		TenantID:             tenantID,
		ScopeType:            scopeType,
		Name:                 name,
		ClientType:           clientType,
		KeyHash:              hashTenantAPIKey(token),
		APIKey:               token,
		FullAccess:           req.FullAccess,
		KnowledgeBaseIDs:     normalizeAPIKeyIDs(req.KnowledgeBaseIDs),
		Capabilities:         capabilities,
		PreserveCapabilities: req.PreserveCapabilities,
		ExpiresAt:            expiresAt,
		OwnerUserID:          ownerUserID,
		TenantScopes:         req.TenantScopes,
	}
	if req.IdentityOnly {
		key.Capabilities, key.KnowledgeBaseIDs = types.StringArray{}, types.StringArray{}
		key.TenantScopes = []types.APIKeyTenantScope{}
	}
	if scopeType == types.APIKeyScopeUserMCP {
		key.APIKey, err = recoverableUserMCPSecret(token)
		if err != nil {
			return nil, err
		}
		key.APIKeyEncrypted = key.APIKey != ""
		key.TokenHint = tenantAPIKeyTokenHint(token)
	}
	if key.FullAccess {
		key.KnowledgeBaseIDs = nil
		key.Capabilities = nil
	}
	if err := s.repo.CreateAPIKey(ctx, key); err != nil {
		return nil, err
	}
	return &interfaces.TenantAPIKeyCreateResult{APIKey: key, Token: token}, nil
}

func (s *tenantAPIKeyService) ListUserMCPAPIKeys(ctx context.Context, userID string) ([]*types.TenantAPIKey, error) {
	keys, err := s.repo.(interfaces.UserMCPAPIKeyRepository).ListUserMCPAPIKeys(ctx, userID)
	if err != nil {
		return nil, types.ErrPersonalIdentityUnavailable
	}
	for _, key := range keys {
		if key.IdentityOnly && key.ValidatePersonalIdentityKey() != nil {
			return nil, types.ErrPersonalIdentityUnavailable
		}
		if len(key.TenantScopes) == 0 {
			err := s.CommitUserMCPKeyAccess(ctx, userID, key.ID, key.KeyHash, types.AuditActionUserMCPKeyRead)
			if err != nil {
				return nil, err
			}
		}
	}
	return keys, nil
}

func (s *tenantAPIKeyService) GetUserMCPAPIKey(ctx context.Context, userID string, id uint64) (*types.TenantAPIKey, error) {
	key, err := s.repo.(interfaces.UserMCPAPIKeyRepository).GetUserMCPAPIKey(ctx, userID, id)
	if errors.Is(err, apprepo.ErrTenantAPIKeyNotFound) || (err == nil && key == nil) {
		return nil, apprepo.ErrTenantAPIKeyNotFound
	}
	if err != nil {
		return nil, types.ErrPersonalIdentityUnavailable
	}
	if key.IdentityOnly && key.ValidatePersonalIdentityKey() != nil {
		return nil, types.ErrPersonalIdentityUnavailable
	}
	if len(key.TenantScopes) == 0 {
		if err := s.CommitUserMCPKeyAccess(ctx, userID, id, key.KeyHash, types.AuditActionUserMCPKeyRead); err != nil {
			return nil, err
		}
	}
	return key, nil
}

// CommitUserMCPKeyAccess requires the repository's atomic audit writer; there
// is no optional handler audit fallback for empty-scope credentials.
func (s *tenantAPIKeyService) CommitUserMCPKeyAccess(ctx context.Context, userID string,
	id uint64, expectedHash string, action types.AuditAction,
) error {
	auditor, ok := s.repo.(interfaces.UserMCPAPIKeyAccessAuditor)
	if !ok {
		return types.ErrPersonalIdentityUnavailable
	}
	err := auditor.CommitUserMCPKeyAccess(ctx, userID, id, expectedHash, action)
	if err != nil && !errors.Is(err, apprepo.ErrTenantAPIKeyNotFound) {
		return types.ErrPersonalIdentityUnavailable
	}
	return err
}

func (s *tenantAPIKeyService) GetUserMCPTenantScope(ctx context.Context, keyID, tenantID uint64) (*types.APIKeyTenantScope, error) {
	return s.repo.(interfaces.UserMCPAPIKeyRepository).GetUserMCPTenantScope(ctx, keyID, tenantID)
}

func (s *tenantAPIKeyService) ReplaceUserMCPAPIKey(ctx context.Context, userID string, key *types.TenantAPIKey) (*types.TenantAPIKey, error) {
	key.Name = strings.TrimSpace(key.Name)
	if key.Name == "" {
		return nil, errors.New("name is required")
	}
	clientType, err := normalizeMCPClientTypeStrict(key.ClientType)
	if err != nil {
		return nil, err
	}
	key.ClientType = clientType
	if key.IdentityOnly {
		current, err := s.repo.(interfaces.UserMCPAPIKeyRepository).GetUserMCPAPIKey(ctx, userID, key.ID)
		if err != nil || current == nil || !current.IdentityOnly {
			return nil, apprepo.ErrTenantAPIKeyNotFound
		}
		key.OwnerUserID, key.ScopeType = current.OwnerUserID, current.ScopeType
		key.PersonalScopeMode = current.PersonalScopeMode
		if (key.KeyHash != "" && key.KeyHash != current.KeyHash) ||
			(!key.UpdatedAt.IsZero() && !key.UpdatedAt.Equal(current.UpdatedAt)) {
			return nil, apprepo.ErrTenantAPIKeyNotFound
		}
		key.KeyHash, key.UpdatedAt = current.KeyHash, current.UpdatedAt
		if err := key.ValidatePersonalIdentityKey(); err != nil {
			return nil, err
		}
	} else {
		capabilities, err := normalizeUserMCPCapabilities([]string(key.Capabilities), false)
		if err != nil {
			return nil, err
		}
		key.Capabilities = capabilities
	}
	if key.ExpiresAt != nil {
		utc := key.ExpiresAt.UTC()
		key.ExpiresAt = &utc
	}
	return s.repo.(interfaces.UserMCPAPIKeyRepository).ReplaceUserMCPAPIKey(ctx, userID, key)
}

func (s *tenantAPIKeyService) RotateUserMCPAPIKey(ctx context.Context, userID string, id uint64, req interfaces.UserMCPAPIKeyRotateRequest) (*interfaces.TenantAPIKeyCreateResult, error) {
	repo := s.repo.(interfaces.UserMCPAPIKeyRepository)
	current, err := repo.GetUserMCPAPIKey(ctx, userID, id)
	if err != nil || current == nil || current.RevokedAt != nil {
		return nil, apprepo.ErrTenantAPIKeyNotFound
	}
	if req.IdentityOnly != nil && *req.IdentityOnly != current.IdentityOnly {
		return nil, errors.New("credential issuance category is immutable")
	}
	now := time.Now().UTC()
	expiresAt := current.ExpiresAt
	if req.ExpirySpecified {
		expiresAt = req.ExpiresAt
	}
	if expiresAt != nil {
		utc := expiresAt.UTC()
		expiresAt = &utc
		if !expiresAt.After(now) {
			return nil, errors.New("expired credentials require a new future expiry or never_expires=true")
		}
	}
	if current.IdentityOnly {
		if err := current.ValidatePersonalIdentityKey(); err != nil {
			return nil, err
		}
	} else {
		if _, err := normalizeUserMCPCapabilities([]string(current.Capabilities), false); err != nil {
			return nil, err
		}
	}
	token, err := generateTenantAPIKeyToken()
	if err != nil {
		return nil, err
	}
	encrypted, err := recoverableUserMCPSecret(token)
	if err != nil {
		return nil, err
	}
	var rotated *types.TenantAPIKey
	if current.IdentityOnly {
		rotator, ok := repo.(interfaces.UserMCPIdentityKeyRotator)
		if !ok {
			return nil, types.ErrPersonalIdentityUnavailable
		}
		rotated, err = rotator.RotateIdentityOnlyUserMCPAPIKey(ctx, userID, id, current.KeyHash,
			current.UpdatedAt, hashTenantAPIKey(token), tenantAPIKeyTokenHint(token), expiresAt, encrypted)
	} else {
		rotated, err = repo.RotateUserMCPAPIKey(ctx, userID, id, current.KeyHash, hashTenantAPIKey(token),
			tenantAPIKeyTokenHint(token), expiresAt, encrypted)
	}
	if err != nil {
		return nil, err
	}
	return &interfaces.TenantAPIKeyCreateResult{APIKey: rotated, Token: token}, nil
}

// Hash authentication remains usable without an encryption key, but no
// recoverable secret is persisted in that case. Never fall back to plaintext.
func recoverableUserMCPSecret(token string) (string, error) {
	key := utils.GetAESKey()
	if key == nil {
		return "", nil
	}
	return utils.EncryptAESGCM(token, key)
}

func (s *tenantAPIKeyService) RevokeUserMCPAPIKey(ctx context.Context, userID string, id uint64) error {
	return s.repo.(interfaces.UserMCPAPIKeyRepository).RevokeUserMCPAPIKey(ctx, userID, id)
}

func (s *tenantAPIKeyService) AuthenticateAPIKey(ctx context.Context, token string) (*types.TenantAPIKey, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, apprepo.ErrTenantAPIKeyNotFound
	}
	key, err := s.repo.GetAPIKeyByHash(ctx, hashTenantAPIKey(token))
	if err != nil {
		return nil, err
	}
	if key.RevokedAt != nil {
		return nil, apprepo.ErrTenantAPIKeyNotFound
	}
	if key.ExpiresAt != nil && time.Now().UTC().After(key.ExpiresAt.UTC()) {
		return nil, apprepo.ErrTenantAPIKeyNotFound
	}
	return key, nil
}

func (s *tenantAPIKeyService) RecordAPIKeyUsed(keyID uint64) {
	s.touchAPIKeyLastUsedAsync(keyID)
}

// touchAPIKeyLastUsedAsync persists last_used_at at most once per key per
// apiKeyLastUsedMinInterval. The write runs in a detached goroutine so auth
// latency is not tied to an UPDATE on the hot path.
func (s *tenantAPIKeyService) touchAPIKeyLastUsedAsync(keyID uint64) {
	now := time.Now().UTC()
	if v, ok := s.lastUsedTouch.Load(keyID); ok {
		if now.Sub(v.(time.Time)) < apiKeyLastUsedMinInterval {
			return
		}
	}
	s.lastUsedTouch.Store(keyID, now)
	go func(id uint64, at time.Time) {
		if err := s.repo.UpdateAPIKeyLastUsed(context.Background(), id, at); err != nil {
			logger.Warnf(context.Background(),
				"failed to update tenant api key last_used_at (id=%d): %v", id, err)
			s.lastUsedTouch.Delete(id)
		}
	}(keyID, now)
}

func (s *tenantAPIKeyService) ListAPIKeys(ctx context.Context, tenantID uint64) ([]*types.TenantAPIKey, error) {
	return s.repo.ListAPIKeys(ctx, tenantID)
}

func (s *tenantAPIKeyService) ListPlatformAPIKeys(ctx context.Context) ([]*types.TenantAPIKey, error) {
	return s.repo.ListPlatformAPIKeys(ctx)
}

// UpdateAPIKey 按创建接口的相同语义更新租户 API Key 配置。
// scoped Key 需要至少一个能力；full-access Key 会清空细粒度能力和知识库范围。
func (s *tenantAPIKeyService) UpdateAPIKey(
	ctx context.Context, req interfaces.TenantAPIKeyUpdateRequest,
) (*types.TenantAPIKey, error) {
	if req.TenantID == 0 {
		return nil, errors.New("tenant_id is required")
	}
	if req.APIKeyID == 0 {
		return nil, errors.New("api_key_id is required")
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return nil, errors.New("name is required")
	}
	capabilities := types.NormalizeAPIKeyCapabilities(types.StringArray(req.Capabilities))
	for _, capability := range capabilities {
		if types.APIKeyCapability(capability) == types.APIKeyCapabilityDeleteContent {
			return nil, errors.New("delete_content requires a personal user_mcp key")
		}
	}
	if !req.FullAccess && len(capabilities) == 0 {
		return nil, errors.New("capabilities are required for scoped API keys")
	}
	expiresAt := req.ExpiresAt
	if expiresAt != nil {
		utc := expiresAt.UTC()
		expiresAt = &utc
	}
	key := &types.TenantAPIKey{
		Name:             name,
		FullAccess:       req.FullAccess,
		KnowledgeBaseIDs: normalizeAPIKeyIDs(req.KnowledgeBaseIDs),
		Capabilities:     capabilities,
		ExpiresAt:        expiresAt,
	}
	if key.FullAccess {
		key.KnowledgeBaseIDs = nil
		key.Capabilities = nil
	}
	return s.repo.UpdateAPIKey(ctx, req.TenantID, req.APIKeyID, key)
}

func (s *tenantAPIKeyService) RevokeAPIKey(ctx context.Context, tenantID uint64, id uint64) error {
	return s.repo.RevokeAPIKey(ctx, tenantID, id)
}

func (s *tenantAPIKeyService) RevokePlatformAPIKey(ctx context.Context, id uint64) error {
	return s.repo.RevokePlatformAPIKey(ctx, id)
}

func (s *tenantAPIKeyService) BackfillMissingKeyHashes(ctx context.Context) (int, error) {
	has, err := s.repo.HasKeysWithPlaceholderHash(ctx)
	if err != nil {
		return 0, err
	}
	if !has {
		return 0, nil
	}
	keys, err := s.repo.ListKeysWithPlaceholderHash(ctx)
	if err != nil {
		return 0, err
	}
	backfilled := 0
	for _, key := range keys {
		if key == nil || strings.TrimSpace(key.APIKey) == "" {
			continue
		}
		hash := hashTenantAPIKey(key.APIKey)
		if key.KeyHash == hash {
			continue
		}
		if err := s.repo.UpdateAPIKeyHash(ctx, key.ID, hash); err != nil {
			return backfilled, err
		}
		backfilled++
	}
	return backfilled, nil
}

func generateTenantAPIKeyToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "sk-" + base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func hashTenantAPIKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func tenantAPIKeyTokenHint(token string) string {
	token = strings.TrimSpace(token)
	if len(token) > 4 {
		token = token[len(token)-4:]
	}
	return "••••" + token
}

func normalizeMCPClientTypeStrict(clientType types.MCPClientType) (types.MCPClientType, error) {
	raw := strings.ToLower(strings.TrimSpace(string(clientType)))
	if raw == "" {
		return types.MCPClientGeneric, nil
	}
	normalized := types.NormalizeMCPClientType(clientType)
	if normalized == types.MCPClientGeneric && raw != string(types.MCPClientGeneric) {
		return "", errors.New("unsupported client_type")
	}
	return normalized, nil
}

func normalizeUserMCPCapabilities(in []string, useDefault bool) (types.StringArray, error) {
	if len(in) == 0 && useDefault {
		return types.WithPersonalMCPBuiltinCapabilities(types.StringArray{
			string(types.APIKeyCapabilityRetrieve), string(types.APIKeyCapabilityChat),
		}), nil
	}
	normalized := types.NormalizeAPIKeyCapabilities(types.StringArray(in))
	if len(normalized) != len(uniqueNonEmptyUserMCPCapabilities(in)) {
		return nil, errors.New("unsupported user_mcp capability")
	}
	for _, capability := range normalized {
		switch types.APIKeyCapability(capability) {
		case types.APIKeyCapabilityRetrieve, types.APIKeyCapabilityChat, types.APIKeyCapabilityReadAgents,
			types.APIKeyCapabilityEnterpriseRetrieve, types.APIKeyCapabilityAddContent,
			types.APIKeyCapabilityDeleteContent:
		default:
			return nil, errors.New("unsupported user_mcp capability")
		}
	}
	if useDefault {
		return types.WithPersonalMCPBuiltinCapabilities(normalized), nil
	}
	if len(normalized) == 0 {
		return nil, errors.New("at least one user_mcp capability is required")
	}
	// Updates and secret rotation must never restore a revoked capability.
	return normalized, nil
}

func uniqueNonEmptyUserMCPCapabilities(in []string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, item := range in {
		item = strings.ToLower(strings.TrimSpace(item))
		if item != "" {
			out[item] = struct{}{}
		}
	}
	return out
}

func normalizeAPIKeyIDs(in []string) types.StringArray {
	out := types.StringArray{}
	seen := map[string]struct{}{}
	for _, id := range in {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}
