package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/handler"
	"github.com/Tencent/WeKnora/internal/middleware"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const tenantlessUserID = "synthetic-tenantless-user"

type userMCPHTTPFixture struct {
	t      *testing.T
	db     *gorm.DB
	engine *gin.Engine
	users  interface {
		GenerateTokens(context.Context, *types.User) (string, string, error)
	}
	tokens map[string]string
}

// newUserMCPHTTPFixture wires the real repositories, JWT middleware and user
// MCP routes against the isolated SQLite fixture. Only the synthetic
// tenantless identity and its preferences are added here.
func newUserMCPHTTPFixture(t *testing.T) *userMCPHTTPFixture {
	t.Helper()
	t.Setenv("SYSTEM_AES_KEY", "0123456789abcdef0123456789abcdef")
	f := fixture.New(t)
	on := true
	cfg := &config.Config{Tenant: &config.TenantConfig{EnableRBAC: &on}}
	g := gin.New()
	members := portalM7Members{documentTestMembers{repo: repository.NewTenantMemberRepository(f.DB)}}
	tenants := documentTestTenants{repo: repository.NewTenantRepository(f.DB)}
	usersService := service.NewUserService(
		cfg, repository.NewUserRepository(f.DB), repository.NewAuthTokenRepository(f.DB),
		tenants, members, nil,
	)
	guards := &rbacGuards{cfg: cfg}
	r := g.Group("/api/v1")
	r.Use(
		middleware.Auth(tenants, usersService, members, nil, cfg),
		guards.ensureAPIKeyAuthorizer().Middleware(),
		middleware.ErrorHandler(),
	)
	keys := service.NewTenantAPIKeyService(repository.NewTenantAPIKeyRepository(f.DB))
	kbService := portalM7KBs{repo: repository.NewKnowledgeBaseRepository(f.DB)}
	tenantHandler := handler.NewTenantHandler(
		tenants, keys, usersService, members, kbService, nil, nil, cfg, nil, nil,
	)
	RegisterUserMCPAPIKeyRoutes(r, tenantHandler)
	return &userMCPHTTPFixture{t: t, db: f.DB, engine: g, users: usersService, tokens: map[string]string{}}
}

func (h *userMCPHTTPFixture) token(id string) string {
	h.t.Helper()
	if token, ok := h.tokens[id]; ok {
		return token
	}
	u, err := repository.NewUserRepository(h.db).GetUserByID(context.Background(), id)
	require.NoError(h.t, err)
	token, _, err := h.users.GenerateTokens(context.Background(), u)
	require.NoError(h.t, err)
	h.tokens[id] = token
	return token
}

func (h *userMCPHTTPFixture) request(method, path, token string, body any) *httptest.ResponseRecorder {
	h.t.Helper()
	var raw []byte
	var err error
	if body != nil {
		raw, err = json.Marshal(body)
		require.NoError(h.t, err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.engine.ServeHTTP(rec, req)
	return rec
}

func (h *userMCPHTTPFixture) createBody(tenantID uint64) map[string]any {
	return map[string]any{
		"name":                "tenantless-personal-key",
		"client_type":         "generic",
		"personal_scope_mode": "dynamic_all",
		"capabilities":        []string{"retrieve", "enterprise_retrieve"},
		"tenant_scopes": []any{map[string]any{
			"tenant_id": tenantID, "kb_scope_mode": "all", "knowledge_bases": []any{},
		}},
	}
}

func (h *userMCPHTTPFixture) execSQL(query string, args ...any) {
	h.t.Helper()
	require.NoError(h.t, h.db.Exec(query, args...).Error)
}

func (h *userMCPHTTPFixture) insertMembership(tenantID uint64, role string) {
	h.t.Helper()
	h.execSQL(
		"INSERT INTO tenant_members(user_id,tenant_id,role,status) VALUES(?,?,?,'active')",
		tenantlessUserID, tenantID, role,
	)
}

func (h *userMCPHTTPFixture) insertTenant(id uint64, name string) {
	h.t.Helper()
	h.execSQL(
		"INSERT INTO tenants(id,name,business,status) VALUES(?,?,'synthetic','active')",
		id, name,
	)
}

func (h *userMCPHTTPFixture) insertTenantlessUser(preferences string, active bool) {
	h.t.Helper()
	require.NoError(h.t, h.db.Exec(
		"INSERT INTO users(id,username,email,password_hash,tenant_id,is_active,preferences)"+
			" VALUES(?,?,?,'synthetic-not-password',NULL,?,?)",
		tenantlessUserID, tenantlessUserID, tenantlessUserID+"@example.invalid", active, preferences,
	).Error)
}

func (h *userMCPHTTPFixture) tenantIDForUser(id string) (uint64, bool) {
	h.t.Helper()
	var raw *uint64
	require.NoError(h.t, h.db.Raw("SELECT tenant_id FROM users WHERE id=?", id).Scan(&raw).Error)
	if raw == nil {
		return 0, true
	}
	return *raw, false
}

func TestUserMCPTenantlessPreferredMembershipCreatesAndOwnsKey(t *testing.T) {
	h := newUserMCPHTTPFixture(t)
	h.insertTenantlessUser(`{"last_active_tenant_id":10015}`, true)
	h.insertTenant(10015, "preferred-space")
	h.insertMembership(1, "viewer")
	h.insertMembership(10015, "contributor")
	token := h.token(tenantlessUserID)

	if tenantID, isNull := h.tenantIDForUser(tenantlessUserID); !isNull || tenantID != 0 {
		t.Fatalf("preferred-membership login repaired home to %d, want NULL preserved", tenantID)
	}

	w := h.request(http.MethodGet, "/api/v1/mcp-api-keys/scope-options", token, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"tenant_id":10015`)
	require.Contains(t, w.Body.String(), `"role":"contributor"`)
	require.Contains(t, w.Body.String(), `"tenant_id":1`)

	w = h.request(http.MethodPost, "/api/v1/mcp-api-keys", token, h.createBody(10015))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	var created struct {
		Data struct {
			ID    uint64 `json:"id"`
			Token string `json:"token"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &created))
	require.NotZero(t, created.Data.ID)
	require.NotEmpty(t, created.Data.Token)

	var row struct {
		TenantID    *uint64
		OwnerUserID *string
		ScopeType   string
	}
	require.NoError(t, h.db.Raw(
		"SELECT tenant_id, owner_user_id, scope_type FROM tenant_api_keys WHERE id=?", created.Data.ID,
	).Scan(&row).Error)
	require.Nil(t, row.TenantID, "personal key must not be bound to a home tenant")
	require.NotNil(t, row.OwnerUserID)
	require.Equal(t, tenantlessUserID, *row.OwnerUserID)
	require.Equal(t, string(types.APIKeyScopeUserMCP), row.ScopeType)
	var scopedTenant uint64
	require.NoError(t, h.db.Raw(
		"SELECT tenant_id FROM api_key_tenant_scopes WHERE api_key_id=?", created.Data.ID,
	).Scan(&scopedTenant).Error)
	require.Equal(t, uint64(10015), scopedTenant)

	// Owner-scoped lifecycle remains available without a home tenant.
	w = h.request(http.MethodGet, "/api/v1/mcp-api-keys", token, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), fmt.Sprint(created.Data.ID))
	revealPath := fmt.Sprintf("/api/v1/mcp-api-keys/%d/reveal", created.Data.ID)
	w = h.request(http.MethodPost, revealPath, token, map[string]any{})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), created.Data.Token)

	// Another account cannot read or revoke the tenantless user's key.
	other := h.token("A")
	w = h.request(http.MethodPost, revealPath, other, map[string]any{})
	require.NotEqual(t, http.StatusOK, w.Code)
	require.NotContains(t, w.Body.String(), created.Data.Token)
	w = h.request(http.MethodDelete, fmt.Sprintf("/api/v1/mcp-api-keys/%d", created.Data.ID), other, nil)
	require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())

	w = h.request(http.MethodDelete, fmt.Sprintf("/api/v1/mcp-api-keys/%d", created.Data.ID), token, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var revokedAt *string
	require.NoError(t, h.db.Raw(
		"SELECT revoked_at FROM tenant_api_keys WHERE id=?", created.Data.ID,
	).Scan(&revokedAt).Error)
	require.NotNil(t, revokedAt)
}

func TestUserMCPTenantlessManagementWithoutMembership(t *testing.T) {
	h := newUserMCPHTTPFixture(t)
	h.insertTenantlessUser(`{}`, true)
	token := h.token(tenantlessUserID)

	for _, path := range []string{"/api/v1/mcp-api-keys", "/api/v1/mcp-api-keys/scope-options"} {
		w := h.request(http.MethodGet, path, token, nil)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}
	w := h.request(http.MethodPost, "/api/v1/mcp-api-keys", token, h.createBody(1))
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"TENANT_REQUIRED"`)
	var count int64
	require.NoError(t, h.db.Model(&types.TenantAPIKey{}).Where("owner_user_id=?", tenantlessUserID).Count(&count).Error)
	require.Zero(t, count, "no key is created without an active membership")
}

func TestPersonalIdentityKeyLiteHTTPRejectsIssuance(t *testing.T) {
	h := newUserMCPHTTPFixture(t)
	h.insertTenantlessUser(`{}`, true)
	token := h.token(tenantlessUserID)
	w := h.request(http.MethodPost, "/api/v1/mcp-api-keys", token, map[string]any{
		"identity_only": true, "name": "business identity", "client_type": "generic",
		"capabilities": []string{}, "tenant_scopes": []any{}, "never_expires": true,
	})
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Contains(t, w.Body.String(), "BUSINESS_DATA_UNSUPPORTED")
	require.False(t, h.db.Migrator().HasColumn(&types.TenantAPIKey{}, "identity_only"))
	var count int64
	require.NoError(t, h.db.Model(&types.TenantAPIKey{}).Where("owner_user_id=?", tenantlessUserID).Count(&count).Error)
	require.Zero(t, count)
}

func TestUserMCPExistingHomeActiveMembershipStillCreates(t *testing.T) {
	h := newUserMCPHTTPFixture(t)
	token := h.token("A")
	if tenantID, isNull := h.tenantIDForUser("A"); isNull || tenantID != 1 {
		t.Fatalf("fixture user A home = %d (null=%v), want 1", tenantID, isNull)
	}
	w := h.request(http.MethodGet, "/api/v1/mcp-api-keys/scope-options", token, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"tenant_id":1`)
	w = h.request(http.MethodPost, "/api/v1/mcp-api-keys", token, h.createBody(1))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
}

func TestUserMCPInactiveTenantIsHiddenAndCreationRejected(t *testing.T) {
	h := newUserMCPHTTPFixture(t)
	require.NoError(t, h.db.Exec("UPDATE tenants SET status='inactive' WHERE id=1").Error)
	token := h.token("A")

	w := h.request(http.MethodGet, "/api/v1/mcp-api-keys/scope-options", token, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.NotContains(t, w.Body.String(), `"tenant_id":1`)

	w = h.request(http.MethodPost, "/api/v1/mcp-api-keys", token, h.createBody(1))
	require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "workspace is not active")
	var count int64
	require.NoError(t, h.db.Model(&types.TenantAPIKey{}).
		Where("owner_user_id='A' AND name=?", "tenantless-personal-key").Count(&count).Error)
	require.Zero(t, count, "inactive tenant must not receive a new key")
}

func TestUserMCPDeletedTenantIsHiddenAndCreationRejected(t *testing.T) {
	h := newUserMCPHTTPFixture(t)
	h.insertTenantlessUser(`{"last_active_tenant_id":2}`, true)
	h.insertTenant(2, "surviving-space")
	h.insertMembership(1, "contributor")
	h.insertMembership(2, "contributor")
	require.NoError(t, h.db.Exec("UPDATE tenants SET deleted_at=CURRENT_TIMESTAMP WHERE id=1").Error)
	token := h.token(tenantlessUserID)

	w := h.request(http.MethodGet, "/api/v1/mcp-api-keys/scope-options", token, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"tenant_id":2`)
	require.NotContains(t, w.Body.String(), `"tenant_id":1`)

	w = h.request(http.MethodPost, "/api/v1/mcp-api-keys", token, h.createBody(1))
	require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "workspace is not active")
	var count int64
	require.NoError(t, h.db.Model(&types.TenantAPIKey{}).Where("owner_user_id=?", tenantlessUserID).Count(&count).Error)
	require.Zero(t, count, "deleted tenant must not receive a new key")
}

func TestUserMCPTenantlessOnlyDeletedTenantMembershipReturnsTenantRequired(t *testing.T) {
	h := newUserMCPHTTPFixture(t)
	h.insertTenantlessUser(`{}`, true)
	h.insertMembership(1, "contributor")
	require.NoError(t, h.db.Exec("UPDATE tenants SET deleted_at=CURRENT_TIMESTAMP WHERE id=1").Error)
	token := h.token(tenantlessUserID)

	w := h.request(http.MethodGet, "/api/v1/mcp-api-keys/scope-options", token, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	w = h.request(http.MethodPost, "/api/v1/mcp-api-keys", token, h.createBody(1))
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
}
