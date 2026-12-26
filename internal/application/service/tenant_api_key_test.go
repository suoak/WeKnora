package service

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	apprepo "github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type fakeTenantAPIKeyRepo struct {
	auditErr            error
	accessAudits        int
	mu                  sync.Mutex
	lastUsedUpdated     chan struct{}
	byHash              map[string]*types.TenantAPIKey
	nextID              uint64
	lastUsedUpdateCount int
}

func (r *fakeTenantAPIKeyRepo) CommitUserMCPKeyAccess(_ context.Context, userID string,
	id uint64, expectedHash string, action types.AuditAction,
) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.auditErr != nil {
		return r.auditErr
	}
	key := r.byHash[expectedHash]
	if key == nil || key.ID != id || key.OwnerUserID == nil || *key.OwnerUserID != userID ||
		(action != types.AuditActionUserMCPKeyRead && action != types.AuditActionUserMCPKeyRevealed) {
		return apprepo.ErrTenantAPIKeyNotFound
	}
	r.accessAudits++
	return nil
}

func TestTenantAPIKeyServiceCreateAPIKeyUsesSKPrefix(t *testing.T) {
	ctx := context.Background()
	repo := newFakeTenantAPIKeyRepo()
	svc := NewTenantAPIKeyService(repo)

	result, err := svc.CreateAPIKey(ctx, interfaces.TenantAPIKeyCreateRequest{
		TenantID: 42,
		Name:     "integration",
	})
	if err != nil {
		t.Fatalf("CreateAPIKey returned error: %v", err)
	}
	if !strings.HasPrefix(result.Token, "sk-") {
		t.Fatalf("created token = %q, want sk- prefix", result.Token)
	}
	if result.APIKey.APIKey != result.Token {
		t.Fatalf("created api_key = %q, want token %q", result.APIKey.APIKey, result.Token)
	}
}

func TestTenantAPIKeyServiceUserMCPForcesBoundedBuiltinCapabilities(t *testing.T) {
	repo := newFakeTenantAPIKeyRepo()
	svc := NewTenantAPIKeyService(repo)
	result, err := svc.CreateAPIKey(context.Background(), interfaces.TenantAPIKeyCreateRequest{
		ScopeType:        types.APIKeyScopeUserMCP,
		OwnerUserID:      "user-1",
		Name:             "assistant",
		FullAccess:       true,
		KnowledgeBaseIDs: []string{"bypass"},
		TenantScopes: []types.APIKeyTenantScope{{
			TenantID: 7, KBScopeMode: types.APIKeyKBScopeAll,
		}},
	})
	if err != nil {
		t.Fatalf("CreateAPIKey returned error: %v", err)
	}
	if result.APIKey.FullAccess || len(result.APIKey.KnowledgeBaseIDs) != 0 {
		t.Fatalf("user MCP key retained elevated scope: %#v", result.APIKey)
	}
	want := types.StringArray{"retrieve", "chat", "add_content"}
	if strings.Join(result.APIKey.Capabilities, ",") != strings.Join(want, ",") {
		t.Fatalf("capabilities = %#v, want %#v", result.APIKey.Capabilities, want)
	}
	if result.APIKey.APIKey != "" || result.APIKey.TokenHint == "" || result.Token == "" {
		t.Fatalf("user MCP secret storage = api_key:%q hint:%q token-present:%v, want hash-only with one-time token",
			result.APIKey.APIKey, result.APIKey.TokenHint, result.Token != "")
	}
	if result.APIKey.ClientType != types.MCPClientGeneric {
		t.Fatalf("default client type = %q, want generic", result.APIKey.ClientType)
	}
	if len(result.APIKey.KeyHash) != 64 || result.APIKey.KeyHash != hashTenantAPIKey(result.Token) {
		t.Fatalf("stored key hash is not the generated token SHA-256: %q", result.APIKey.KeyHash)
	}
	if wantHint := tenantAPIKeyTokenHint(result.Token); result.APIKey.TokenHint != wantHint {
		t.Fatalf("token hint = %q, want %q", result.APIKey.TokenHint, wantHint)
	}
}

func TestTenantAPIKeyServiceUserMCPRejectsElevatedCapabilities(t *testing.T) {
	svc := NewTenantAPIKeyService(newFakeTenantAPIKeyRepo())
	_, err := svc.CreateAPIKey(context.Background(), interfaces.TenantAPIKeyCreateRequest{
		ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: "user-1", Name: "unsafe",
		Capabilities: []string{"retrieve", "manage_kbs"},
		TenantScopes: []types.APIKeyTenantScope{{TenantID: 7, KBScopeMode: types.APIKeyKBScopeAll}},
	})
	if err == nil {
		t.Fatal("elevated user MCP capability was accepted")
	}
}

func TestTenantAPIKeyServicePersistsNewUserMCPHashOnly(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err = db.AutoMigrate(&types.TenantAPIKey{}, &types.APIKeyTenantScope{}, &types.APIKeyKnowledgeBaseScope{}); err != nil {
		t.Fatal(err)
	}
	svc := NewTenantAPIKeyService(apprepo.NewTenantAPIKeyRepository(db))
	created, err := svc.CreateAPIKey(context.Background(), interfaces.TenantAPIKeyCreateRequest{
		ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: "owner-1", Name: "hash-only",
		ClientType:   types.MCPClientWorkBuddy,
		TenantScopes: []types.APIKeyTenantScope{{TenantID: 7, KBScopeMode: types.APIKeyKBScopeAll}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var stored struct {
		KeyHash   string
		APIKey    string
		TokenHint string
	}
	if err = db.Table("tenant_api_keys").Select("key_hash, api_key, token_hint").Where("id=?", created.APIKey.ID).Scan(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if stored.APIKey != "" || stored.KeyHash != hashTenantAPIKey(created.Token) || stored.TokenHint != tenantAPIKeyTokenHint(created.Token) {
		t.Fatalf("stored credential is not hash-only: api_key=%q hash=%q hint=%q", stored.APIKey, stored.KeyHash, stored.TokenHint)
	}
	if created.APIKey.ClientType != types.MCPClientWorkBuddy {
		t.Fatalf("client type = %q, want workbuddy", created.APIKey.ClientType)
	}
}

func TestTenantAPIKeyServiceRejectsUnknownUserMCPClientType(t *testing.T) {
	svc := NewTenantAPIKeyService(newFakeTenantAPIKeyRepo())
	_, err := svc.CreateAPIKey(context.Background(), interfaces.TenantAPIKeyCreateRequest{
		ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: "user-1", Name: "future-client",
		ClientType:   types.MCPClientType("not-yet-supported"),
		TenantScopes: []types.APIKeyTenantScope{{TenantID: 7, KBScopeMode: types.APIKeyKBScopeAll}},
	})
	if err == nil {
		t.Fatal("unknown client_type was accepted by application validation")
	}
}

func newFakeTenantAPIKeyRepo() *fakeTenantAPIKeyRepo {
	return &fakeTenantAPIKeyRepo{byHash: map[string]*types.TenantAPIKey{}, nextID: 1, lastUsedUpdated: make(chan struct{}, 1)}
}

func (r *fakeTenantAPIKeyRepo) lastUsedCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastUsedUpdateCount
}

func (r *fakeTenantAPIKeyRepo) CreateAPIKey(_ context.Context, key *types.TenantAPIKey) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.byHash[key.KeyHash]; ok {
		return errors.New("duplicate key hash")
	}
	cp := *key
	cp.ID = r.nextID
	r.nextID++
	r.byHash[cp.KeyHash] = &cp
	key.ID = cp.ID
	return nil
}

func (r *fakeTenantAPIKeyRepo) GetAPIKeyByHash(_ context.Context, hash string) (*types.TenantAPIKey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key, ok := r.byHash[hash]
	if !ok {
		return nil, apprepo.ErrTenantAPIKeyNotFound
	}
	cp := *key
	return &cp, nil
}

func (r *fakeTenantAPIKeyRepo) ListAPIKeys(_ context.Context, tenantID uint64) ([]*types.TenantAPIKey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []*types.TenantAPIKey{}
	for _, key := range r.byHash {
		if key.TenantIDValue() == tenantID && key.RevokedAt == nil {
			cp := *key
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (r *fakeTenantAPIKeyRepo) ListPlatformAPIKeys(_ context.Context) ([]*types.TenantAPIKey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []*types.TenantAPIKey{}
	for _, key := range r.byHash {
		if key.IsPlatform() && key.RevokedAt == nil {
			cp := *key
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (r *fakeTenantAPIKeyRepo) RevokeAPIKey(_ context.Context, tenantID uint64, id uint64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for _, key := range r.byHash {
		if key.ID == id && key.TenantIDValue() == tenantID && key.RevokedAt == nil {
			key.RevokedAt = &now
			return nil
		}
	}
	return apprepo.ErrTenantAPIKeyNotFound
}

// UpdateAPIKey 模拟仓储的租户边界并覆盖 API Key 的可配置属性。
// 传入租户 ID、Key ID 和新配置，返回更新后的 Key；跨租户或已撤销目标返回未找到。
func (r *fakeTenantAPIKeyRepo) UpdateAPIKey(
	_ context.Context, tenantID uint64, id uint64, update *types.TenantAPIKey,
) (*types.TenantAPIKey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, key := range r.byHash {
		if key.ID == id && key.TenantIDValue() == tenantID && key.RevokedAt == nil {
			key.Name = update.Name
			key.FullAccess = update.FullAccess
			key.KnowledgeBaseIDs = append(types.StringArray(nil), update.KnowledgeBaseIDs...)
			key.Capabilities = append(types.StringArray(nil), update.Capabilities...)
			key.ExpiresAt = update.ExpiresAt
			cp := *key
			return &cp, nil
		}
	}
	return nil, apprepo.ErrTenantAPIKeyNotFound
}

// TestTenantAPIKeyServiceUpdateNormalizesConfiguration 验证通用更新的输入规范化。
// 输入包含重复 ID/能力和 UTC+8 到期时间，输出应去重、清理名称并统一为 UTC。
func TestTenantAPIKeyServiceUpdateNormalizesConfiguration(t *testing.T) {
	ctx := context.Background()
	repo := newFakeTenantAPIKeyRepo()
	svc := NewTenantAPIKeyService(repo)
	created, err := svc.CreateAPIKey(ctx, interfaces.TenantAPIKeyCreateRequest{
		TenantID: 42, Name: "scoped", Capabilities: []string{"retrieve"},
	})
	if err != nil {
		t.Fatalf("CreateAPIKey returned error: %v", err)
	}

	expiresAt := time.Date(2026, 9, 1, 12, 0, 0, 0, time.FixedZone("UTC+8", 8*60*60))
	updated, err := svc.UpdateAPIKey(ctx, interfaces.TenantAPIKeyUpdateRequest{
		TenantID: 42, APIKeyID: created.APIKey.ID,
		Name: " updated ", Capabilities: []string{"retrieve", "chat", "retrieve"},
		KnowledgeBaseIDs: []string{" kb-1 ", "", "kb-2", "kb-1"},
		ExpiresAt:        &expiresAt,
	})
	if err != nil {
		t.Fatalf("UpdateAPIKey returned error: %v", err)
	}
	if updated.Name != "updated" {
		t.Fatalf("name = %q, want updated", updated.Name)
	}
	if got, want := []string(updated.KnowledgeBaseIDs), []string{"kb-1", "kb-2"}; !apiKeyEqualStrings(got, want) {
		t.Fatalf("knowledge_base_ids = %#v, want %#v", got, want)
	}
	if got, want := []string(updated.Capabilities), []string{"retrieve", "chat"}; !apiKeyEqualStrings(got, want) {
		t.Fatalf("capabilities = %#v, want %#v", got, want)
	}
	if updated.ExpiresAt == nil || updated.ExpiresAt.Location() != time.UTC {
		t.Fatalf("expires_at = %v, want UTC", updated.ExpiresAt)
	}

	full, err := svc.UpdateAPIKey(ctx, interfaces.TenantAPIKeyUpdateRequest{
		TenantID: 42, APIKeyID: created.APIKey.ID, Name: "full", FullAccess: true,
		KnowledgeBaseIDs: []string{"kb-ignored"}, Capabilities: []string{"retrieve"},
	})
	if err != nil {
		t.Fatalf("updating to full access returned error: %v", err)
	}
	if !full.FullAccess || len(full.KnowledgeBaseIDs) != 0 || len(full.Capabilities) != 0 {
		t.Fatalf("full access scope = full:%v kbs:%v caps:%v, want true/empty/empty",
			full.FullAccess, full.KnowledgeBaseIDs, full.Capabilities)
	}
}

func apiKeyEqualStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (r *fakeTenantAPIKeyRepo) RevokePlatformAPIKey(_ context.Context, id uint64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for _, key := range r.byHash {
		if key.ID == id && key.IsPlatform() && key.RevokedAt == nil {
			key.RevokedAt = &now
			return nil
		}
	}
	return apprepo.ErrTenantAPIKeyNotFound
}

func (r *fakeTenantAPIKeyRepo) UpdateAPIKeyHash(_ context.Context, id uint64, hash string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for oldHash, key := range r.byHash {
		if key.ID == id && key.RevokedAt == nil {
			delete(r.byHash, oldHash)
			key.KeyHash = hash
			r.byHash[hash] = key
			return nil
		}
	}
	return apprepo.ErrTenantAPIKeyNotFound
}

func (r *fakeTenantAPIKeyRepo) HasKeysWithPlaceholderHash(_ context.Context) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, key := range r.byHash {
		if key.RevokedAt == nil && strings.HasPrefix(key.KeyHash, "migrated-tenant-") {
			return true, nil
		}
	}
	return false, nil
}

func (r *fakeTenantAPIKeyRepo) ListKeysWithPlaceholderHash(_ context.Context) ([]*types.TenantAPIKey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []*types.TenantAPIKey{}
	for _, key := range r.byHash {
		if key.RevokedAt == nil && strings.HasPrefix(key.KeyHash, "migrated-tenant-") {
			cp := *key
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (r *fakeTenantAPIKeyRepo) UpdateAPIKeyLastUsed(_ context.Context, id uint64, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastUsedUpdateCount++
	for _, key := range r.byHash {
		if key.ID == id && key.RevokedAt == nil {
			key.LastUsedAt = &at
		}
	}
	select {
	case r.lastUsedUpdated <- struct{}{}:
	default:
	}
	return nil
}

func (r *fakeTenantAPIKeyRepo) ListUserMCPAPIKeys(_ context.Context, userID string) ([]*types.TenantAPIKey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []*types.TenantAPIKey{}
	for _, key := range r.byHash {
		if key.IsUserMCP() && key.OwnerUserID != nil && *key.OwnerUserID == userID {
			cp := *key
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (r *fakeTenantAPIKeyRepo) GetUserMCPAPIKey(_ context.Context, userID string, id uint64) (*types.TenantAPIKey, error) {
	rows, _ := r.ListUserMCPAPIKeys(context.Background(), userID)
	for _, key := range rows {
		if key.ID == id {
			return key, nil
		}
	}
	return nil, apprepo.ErrTenantAPIKeyNotFound
}

func (r *fakeTenantAPIKeyRepo) GetUserMCPTenantScope(_ context.Context, keyID, tenantID uint64) (*types.APIKeyTenantScope, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, key := range r.byHash {
		if key.ID != keyID {
			continue
		}
		for _, scope := range key.TenantScopes {
			if scope.TenantID == tenantID {
				cp := scope
				return &cp, nil
			}
		}
	}
	return nil, apprepo.ErrTenantAPIKeyNotFound
}

func (r *fakeTenantAPIKeyRepo) ReplaceUserMCPAPIKey(_ context.Context, userID string, update *types.TenantAPIKey) (*types.TenantAPIKey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, key := range r.byHash {
		if key.ID == update.ID && key.IsUserMCP() && key.OwnerUserID != nil && *key.OwnerUserID == userID && key.RevokedAt == nil {
			key.Name, key.ClientType, key.Capabilities, key.ExpiresAt = update.Name, update.ClientType, update.Capabilities, update.ExpiresAt
			key.TenantScopes = update.TenantScopes
			cp := *key
			return &cp, nil
		}
	}
	return nil, apprepo.ErrTenantAPIKeyNotFound
}

func (r *fakeTenantAPIKeyRepo) RotateUserMCPAPIKey(_ context.Context, userID string, id uint64, expectedHash, newHash, tokenHint string, expiresAt *time.Time, encryptedSecret ...string) (*types.TenantAPIKey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key, ok := r.byHash[expectedHash]
	if !ok || key.ID != id || !key.IsUserMCP() || key.OwnerUserID == nil || *key.OwnerUserID != userID || key.RevokedAt != nil {
		return nil, apprepo.ErrTenantAPIKeyNotFound
	}
	delete(r.byHash, expectedHash)
	key.KeyHash, key.TokenHint, key.APIKey, key.ExpiresAt = newHash, tokenHint, "", expiresAt
	if len(encryptedSecret) == 1 {
		key.APIKey = encryptedSecret[0]
	}
	r.byHash[newHash] = key
	cp := *key
	return &cp, nil
}

func (r *fakeTenantAPIKeyRepo) RevokeUserMCPAPIKey(_ context.Context, userID string, id uint64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, key := range r.byHash {
		if key.ID == id && key.IsUserMCP() && key.OwnerUserID != nil && *key.OwnerUserID == userID && key.RevokedAt == nil {
			now := time.Now().UTC()
			key.RevokedAt = &now
			return nil
		}
	}
	return apprepo.ErrTenantAPIKeyNotFound
}

func TestTenantAPIKeyServiceRotateUserMCPInvalidatesOldToken(t *testing.T) {
	ctx := context.Background()
	repo := newFakeTenantAPIKeyRepo()
	svc := NewTenantAPIKeyService(repo)
	created, err := svc.CreateAPIKey(ctx, interfaces.TenantAPIKeyCreateRequest{
		ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: "user-1", Name: "rotate",
		TenantScopes: []types.APIKeyTenantScope{{TenantID: 7, KBScopeMode: types.APIKeyKBScopeAll}},
	})
	if err != nil {
		t.Fatal(err)
	}
	rotated, err := svc.(interfaces.UserMCPAPIKeyService).RotateUserMCPAPIKey(ctx, "user-1", created.APIKey.ID, interfaces.UserMCPAPIKeyRotateRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if rotated.Token == created.Token || rotated.APIKey.APIKey != "" || rotated.APIKey.TokenHint == "" {
		t.Fatalf("invalid rotation result: %#v", rotated.APIKey)
	}
	if _, err = svc.AuthenticateAPIKey(ctx, created.Token); err == nil {
		t.Fatal("old token authenticated after rotation")
	}
	if _, err = svc.AuthenticateAPIKey(ctx, rotated.Token); err != nil {
		t.Fatalf("new token did not authenticate: %v", err)
	}
}

func TestTenantAPIKeyServiceUpdatesUserMCPCapabilitiesWithinAllowList(t *testing.T) {
	ctx := context.Background()
	repo := newFakeTenantAPIKeyRepo()
	svc := NewTenantAPIKeyService(repo)
	created, err := svc.CreateAPIKey(ctx, interfaces.TenantAPIKeyCreateRequest{
		ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: "user-1", Name: "caps",
		TenantScopes: []types.APIKeyTenantScope{{TenantID: 7, KBScopeMode: types.APIKeyKBScopeAll}},
	})
	if err != nil {
		t.Fatal(err)
	}
	userSvc := svc.(interfaces.UserMCPAPIKeyService)
	updated, err := userSvc.ReplaceUserMCPAPIKey(ctx, "user-1", &types.TenantAPIKey{
		ID: created.APIKey.ID, Name: "caps", ClientType: types.MCPClientWorkMate,
		Capabilities: types.StringArray{"retrieve", "read_agents"}, TenantScopes: created.APIKey.TenantScopes,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(updated.Capabilities, ","); got != "retrieve,read_agents" {
		t.Fatalf("capabilities = %s", got)
	}
	_, err = userSvc.ReplaceUserMCPAPIKey(ctx, "user-1", &types.TenantAPIKey{
		ID: created.APIKey.ID, Name: "caps", Capabilities: types.StringArray{"manage_kbs"}, TenantScopes: created.APIKey.TenantScopes,
	})
	if err == nil {
		t.Fatal("manage_kbs update was accepted")
	}
}

func TestTenantAPIKeyServiceAllowsExpiredUserMCPRotationWithNewExpiry(t *testing.T) {
	ctx := context.Background()
	repo := newFakeTenantAPIKeyRepo()
	svc := NewTenantAPIKeyService(repo)
	expired := time.Now().UTC().Add(-time.Hour)
	created, err := svc.CreateAPIKey(ctx, interfaces.TenantAPIKeyCreateRequest{
		ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: "user-1", Name: "expired",
		ExpiresAt: &expired, TenantScopes: []types.APIKeyTenantScope{{TenantID: 7, KBScopeMode: types.APIKeyKBScopeAll}},
	})
	if err != nil {
		t.Fatal(err)
	}
	future := time.Now().UTC().Add(24 * time.Hour)
	rotated, err := svc.(interfaces.UserMCPAPIKeyService).RotateUserMCPAPIKey(ctx, "user-1", created.APIKey.ID, interfaces.UserMCPAPIKeyRotateRequest{
		ExpirySpecified: true,
		ExpiresAt:       &future,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.AuthenticateAPIKey(ctx, rotated.Token); err != nil {
		t.Fatalf("rotated expired credential did not authenticate: %v", err)
	}
	requireTime := rotated.APIKey.ExpiresAt
	if requireTime == nil || !requireTime.Equal(future) {
		t.Fatalf("rotated expiry = %v, want %v", requireTime, future)
	}
}

func TestTenantAPIKeyTokenHintPreservesMixedCaseSuffix(t *testing.T) {
	if got := tenantAPIKeyTokenHint("wk_synthetic_aB3x"); got != "••••aB3x" {
		t.Fatalf("token hint = %q, want %q", got, "••••aB3x")
	}
}

func TestTenantAPIKeyServiceRotatePreservesExpirationPolicy(t *testing.T) {
	ctx := context.Background()

	t.Run("long-lived remains long-lived", func(t *testing.T) {
		repo := newFakeTenantAPIKeyRepo()
		svc := NewTenantAPIKeyService(repo)
		created, err := svc.CreateAPIKey(ctx, interfaces.TenantAPIKeyCreateRequest{
			ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: "user-1", Name: "long-lived",
			TenantScopes: []types.APIKeyTenantScope{{TenantID: 7, KBScopeMode: types.APIKeyKBScopeAll}},
		})
		if err != nil {
			t.Fatal(err)
		}
		rotated, err := svc.(interfaces.UserMCPAPIKeyService).RotateUserMCPAPIKey(ctx, "user-1", created.APIKey.ID, interfaces.UserMCPAPIKeyRotateRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if rotated.APIKey.ExpiresAt != nil {
			t.Fatalf("long-lived expiry changed to %v", rotated.APIKey.ExpiresAt)
		}
	})

	t.Run("existing expiry remains unchanged", func(t *testing.T) {
		repo := newFakeTenantAPIKeyRepo()
		svc := NewTenantAPIKeyService(repo)
		original := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second)
		created, err := svc.CreateAPIKey(ctx, interfaces.TenantAPIKeyCreateRequest{
			ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: "user-1", Name: "dated",
			ExpiresAt: &original, TenantScopes: []types.APIKeyTenantScope{{TenantID: 7, KBScopeMode: types.APIKeyKBScopeAll}},
		})
		if err != nil {
			t.Fatal(err)
		}
		rotated, err := svc.(interfaces.UserMCPAPIKeyService).RotateUserMCPAPIKey(ctx, "user-1", created.APIKey.ID, interfaces.UserMCPAPIKeyRotateRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if rotated.APIKey.ExpiresAt == nil || !rotated.APIKey.ExpiresAt.Equal(original) {
			t.Fatalf("rotated expiry = %v, want %v", rotated.APIKey.ExpiresAt, original)
		}
	})
}

func TestTenantAPIKeyServiceExpiredRotateRequiresExplicitPolicy(t *testing.T) {
	ctx := context.Background()
	repo := newFakeTenantAPIKeyRepo()
	svc := NewTenantAPIKeyService(repo)
	expired := time.Now().UTC().Add(-time.Hour)
	created, err := svc.CreateAPIKey(ctx, interfaces.TenantAPIKeyCreateRequest{
		ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: "user-1", Name: "expired-policy",
		ExpiresAt: &expired, TenantScopes: []types.APIKeyTenantScope{{TenantID: 7, KBScopeMode: types.APIKeyKBScopeAll}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.(interfaces.UserMCPAPIKeyService).RotateUserMCPAPIKey(ctx, "user-1", created.APIKey.ID, interfaces.UserMCPAPIKeyRotateRequest{}); err == nil {
		t.Fatal("expired credential rotated without an explicit new expiry policy")
	}
	rotated, err := svc.(interfaces.UserMCPAPIKeyService).RotateUserMCPAPIKey(ctx, "user-1", created.APIKey.ID, interfaces.UserMCPAPIKeyRotateRequest{ExpirySpecified: true})
	if err != nil {
		t.Fatalf("expired credential with explicit never-expires policy failed: %v", err)
	}
	if rotated.APIKey.ExpiresAt != nil {
		t.Fatalf("explicit never-expires resulted in %v", rotated.APIKey.ExpiresAt)
	}
}

func TestTenantAPIKeyServiceAuthenticateDoesNotTouchUsageBeforeMiddlewareSuccess(t *testing.T) {
	ctx := context.Background()
	repo := newFakeTenantAPIKeyRepo()
	svc := NewTenantAPIKeyService(repo)
	created, err := svc.CreateAPIKey(ctx, interfaces.TenantAPIKeyCreateRequest{TenantID: 42, Name: "usage"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.AuthenticateAPIKey(ctx, created.Token); err != nil {
		t.Fatal(err)
	}
	time.Sleep(25 * time.Millisecond)
	if count := repo.lastUsedCount(); count != 0 {
		t.Fatalf("authentication lookup touched usage before middleware validation: %d", count)
	}
}

func TestTenantAPIKeyServiceBackfillMissingKeyHashes(t *testing.T) {
	ctx := context.Background()
	repo := newFakeTenantAPIKeyRepo()
	svc := NewTenantAPIKeyService(repo)

	token := "sk-legacy-token-value"
	legacy := &types.TenantAPIKey{
		TenantID:   uint64Pointer(7),
		Name:       "legacy",
		KeyHash:    "migrated-tenant-7",
		APIKey:     token,
		FullAccess: true,
	}
	if err := repo.CreateAPIKey(ctx, legacy); err != nil {
		t.Fatalf("CreateAPIKey returned error: %v", err)
	}

	n, err := svc.BackfillMissingKeyHashes(ctx)
	if err != nil {
		t.Fatalf("BackfillMissingKeyHashes returned error: %v", err)
	}
	if n != 1 {
		t.Fatalf("backfilled = %d, want 1", n)
	}
	if _, err := svc.AuthenticateAPIKey(ctx, token); err != nil {
		t.Fatalf("AuthenticateAPIKey after backfill returned error: %v", err)
	}
	if n, err := svc.BackfillMissingKeyHashes(ctx); err != nil || n != 0 {
		t.Fatalf("second BackfillMissingKeyHashes = (%d, %v), want (0, nil)", n, err)
	}
}

func uint64Pointer(value uint64) *uint64 { return &value }

func TestTenantAPIKeyServiceCreatesPlatformKeyWithoutTenant(t *testing.T) {
	repo := newFakeTenantAPIKeyRepo()
	svc := NewTenantAPIKeyService(repo)
	created, err := svc.CreateAPIKey(context.Background(), interfaces.TenantAPIKeyCreateRequest{
		ScopeType:    types.APIKeyScopePlatform,
		Name:         "automation",
		Capabilities: []string{string(types.APIKeyCapabilityRetrieve)},
	})
	if err != nil {
		t.Fatalf("CreateAPIKey returned error: %v", err)
	}
	if !created.APIKey.IsPlatform() || created.APIKey.TenantID != nil {
		t.Fatalf("created key scope = %q tenant=%v, want platform with nil tenant", created.APIKey.ScopeType, created.APIKey.TenantID)
	}
	if created.APIKey.FullAccess {
		t.Fatal("platform API key must not be full-access")
	}
}

func TestTenantAPIKeyServiceRejectsFullAccessPlatformKey(t *testing.T) {
	svc := NewTenantAPIKeyService(newFakeTenantAPIKeyRepo())
	_, err := svc.CreateAPIKey(context.Background(), interfaces.TenantAPIKeyCreateRequest{
		ScopeType: types.APIKeyScopePlatform,
		Name:      "unsafe", FullAccess: true,
	})
	if err == nil {
		t.Fatal("full-access platform key should be rejected")
	}
}

func TestTenantAPIKeyServiceRevokeAPIKey(t *testing.T) {
	ctx := context.Background()
	repo := newFakeTenantAPIKeyRepo()
	svc := NewTenantAPIKeyService(repo)

	created, err := svc.CreateAPIKey(ctx, interfaces.TenantAPIKeyCreateRequest{
		TenantID: 42,
		Name:     "integration",
	})
	if err != nil {
		t.Fatalf("CreateAPIKey returned error: %v", err)
	}
	if err := svc.RevokeAPIKey(ctx, 42, created.APIKey.ID); err != nil {
		t.Fatalf("RevokeAPIKey returned error: %v", err)
	}
	if _, err := svc.AuthenticateAPIKey(ctx, created.Token); err == nil {
		t.Fatal("revoked key should not authenticate")
	}
}

func TestTenantAPIKeyServiceAuthenticateThrottlesLastUsedUpdates(t *testing.T) {
	ctx := context.Background()
	repo := newFakeTenantAPIKeyRepo()
	svc := NewTenantAPIKeyService(repo)

	created, err := svc.CreateAPIKey(ctx, interfaces.TenantAPIKeyCreateRequest{
		TenantID: 42,
		Name:     "integration",
	})
	if err != nil {
		t.Fatalf("CreateAPIKey returned error: %v", err)
	}

	for i := 0; i < 5; i++ {
		if _, err := svc.AuthenticateAPIKey(ctx, created.Token); err != nil {
			t.Fatalf("AuthenticateAPIKey #%d returned error: %v", i+1, err)
		}
		svc.(interfaces.TenantAPIKeyUsageRecorder).RecordAPIKeyUsed(created.APIKey.ID)
	}

	select {
	case <-repo.lastUsedUpdated:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("asynchronous last_used update did not complete")
	}
	if count := repo.lastUsedCount(); count != 1 {
		t.Fatalf("last_used update count = %d, want 1 (throttled async write)", count)
	}
}

func TestTenantAPIKeyServiceAuthenticateRejectsExpiredKey(t *testing.T) {
	ctx := context.Background()
	repo := newFakeTenantAPIKeyRepo()
	svc := NewTenantAPIKeyService(repo)

	expired := time.Now().UTC().Add(-time.Minute)
	created, err := svc.CreateAPIKey(ctx, interfaces.TenantAPIKeyCreateRequest{
		TenantID:  42,
		Name:      "short-lived",
		ExpiresAt: &expired,
	})
	if err != nil {
		t.Fatalf("CreateAPIKey returned error: %v", err)
	}
	if _, err := svc.AuthenticateAPIKey(ctx, created.Token); err == nil {
		t.Fatal("expired key should not authenticate")
	}
}
