package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/handler"
	"github.com/Tencent/WeKnora/internal/middleware"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

const (
	identityHTTPOwner = "11111111-1111-1111-1111-111111111111"
	identityHTTPOther = "22222222-2222-2222-2222-222222222222"
	identityHTTPGone  = "33333333-3333-3333-3333-333333333333"
	identityHTTPRoot  = "/api/v1/mcp-api-keys"
)

type identityPGHTTP struct {
	*userMCPHTTPFixture
	server *httptest.Server
	client *http.Client
	keys   interfaces.TenantAPIKeyService
}

type identityHTTPResponse struct {
	status int
	body   []byte
	err    error
}

// newIdentityPGHTTP uses a unique schema in the existing disposable loopback
// mcp_usage fixture. JWT creation/validation, Gorm repositories, key services,
// middleware, route guards and handlers are production implementations.
func newIdentityPGHTTP(t *testing.T) *identityPGHTTP {
	t.Helper()
	dsn := os.Getenv("MCP_USAGE_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("isolated MCP usage PostgreSQL fixture is not configured")
	}
	pg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid isolated HTTP fixture configuration")
	}
	if pg.Database != "mcp_usage" || (pg.Host != "127.0.0.1" && pg.Host != "localhost") {
		t.Fatal("identity HTTP requires the local disposable mcp_usage database")
	}
	t.Setenv("SYSTEM_AES_KEY", "0123456789abcdef0123456789abcdef")
	schema := "identity_http_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quoted := pgx.Identifier{schema}.Sanitize()
	admin := stdlib.OpenDB(*pg)
	t.Cleanup(func() { _ = admin.Close() })
	setup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err = admin.ExecContext(setup, "CREATE SCHEMA "+quoted)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = admin.ExecContext(ctx, "DROP SCHEMA "+quoted+" CASCADE")
	})
	pg.RuntimeParams["search_path"] = schema
	pool := stdlib.OpenDB(*pg)
	pool.SetMaxOpenConns(8)
	pool.SetMaxIdleConns(2)
	t.Cleanup(func() { _ = pool.Close() })
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: pool}), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent), DisableForeignKeyConstraintWhenMigrating: true,
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&types.Tenant{}, &types.User{}, &types.AuthToken{}, &types.TenantMember{},
		&types.TenantAPIKey{}, &types.APIKeyTenantScope{}, &types.APIKeyKnowledgeBaseScope{}, &types.AuditLog{}))
	raw, err := os.ReadFile(filepath.Join("..", "..", "migrations", "versioned",
		"003075_business_data_governance.up.sql"))
	require.NoError(t, err)
	start := strings.Index(string(raw), "ALTER TABLE tenant_api_keys")
	require.GreaterOrEqual(t, start, 0)
	require.NoError(t, db.Exec(string(raw[start:])).Error, "use the real identity column/constraint")
	for _, id := range []string{identityHTTPOwner, identityHTTPOther, identityHTTPGone} {
		require.NoError(t, db.Exec(`INSERT INTO users
(id,username,email,password_hash,tenant_id,is_active,preferences)
VALUES (?,?,?,'synthetic-not-password',NULL,true,'{}'::jsonb)`, id, id, id+"@example.invalid").Error)
	}
	require.NoError(t, db.Create(&types.Tenant{ID: 11, Name: "synthetic API-key workspace", Status: "active"}).Error)
	require.NoError(t, db.Create(&types.User{
		ID:       "44444444-4444-4444-4444-444444444444",
		Username: "synthetic tenant owner", Email: "synthetic-tenant@example.invalid", PasswordHash: "synthetic",
		TenantID: 11, IsActive: true,
	}).Error)
	on := true
	cfg := &config.Config{Tenant: &config.TenantConfig{EnableRBAC: &on}}
	members := portalM7Members{documentTestMembers{repo: repository.NewTenantMemberRepository(db)}}
	tenants := documentTestTenants{repo: repository.NewTenantRepository(db)}
	users := service.NewUserService(cfg, repository.NewUserRepository(db), repository.NewAuthTokenRepository(db),
		tenants, members, nil)
	keys := service.NewTenantAPIKeyService(repository.NewTenantAPIKeyRepository(db))
	guards := &rbacGuards{cfg: cfg}
	g := gin.New()
	g.ContextWithFallback = true
	g.Use(middleware.RequestID(), middleware.Logger(), middleware.Recovery(), middleware.ErrorHandler())
	r := g.Group("/api/v1", middleware.Auth(tenants, users, members, keys, cfg),
		guards.ensureAPIKeyAuthorizer().Middleware())
	kbs := portalM7KBs{repo: repository.NewKnowledgeBaseRepository(db)}
	handler := handler.NewTenantHandler(tenants, keys, users, members, kbs, nil, nil, cfg, nil, nil)
	RegisterUserMCPAPIKeyRoutes(r, handler)
	r.GET("/identity-fixture/tenant-only", func(c *gin.Context) { c.Status(200) })
	server := httptest.NewServer(g)
	t.Cleanup(server.Close)
	client := server.Client()
	client.Timeout = 5 * time.Second
	return &identityPGHTTP{userMCPHTTPFixture: &userMCPHTTPFixture{
		t: t, db: db, engine: g, users: users, tokens: map[string]string{},
	}, server: server, client: client, keys: keys}
}

// call contains no testing assertions so parallel HTTP requests report back to
// the parent test instead of invoking Fatal from a request goroutine.
func (h *identityPGHTTP) call(method, path, token string, body any, headers map[string]string) identityHTTPResponse {
	var raw []byte
	var err error
	if body != nil {
		raw, err = json.Marshal(body)
		if err != nil {
			return identityHTTPResponse{err: err}
		}
	}
	request, err := http.NewRequest(method, h.server.URL+path, bytes.NewReader(raw))
	if err != nil {
		return identityHTTPResponse{err: err}
	}
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := h.client.Do(request)
	if err != nil {
		return identityHTTPResponse{err: err}
	}
	encoded, err := io.ReadAll(io.LimitReader(response.Body, 65537))
	if closeErr := response.Body.Close(); err == nil {
		err = closeErr
	}
	if len(encoded) > 65536 && err == nil {
		err = fmt.Errorf("HTTP fixture response exceeds bound")
	}
	return identityHTTPResponse{status: response.StatusCode, body: encoded, err: err}
}

func (h *identityPGHTTP) create(owner string) (uint64, string) {
	h.t.Helper()
	response := h.call(http.MethodPost, identityHTTPRoot, h.token(owner), map[string]any{
		"identity_only": true, "name": "synthetic identity", "client_type": "generic",
		"personal_scope_mode": "fixed", "capabilities": []any{}, "tenant_scopes": []any{}, "never_expires": true,
	}, nil)
	require.NoError(h.t, response.err)
	require.Equal(h.t, http.StatusCreated, response.status)
	var result struct {
		Data struct {
			ID           uint64   `json:"id"`
			Token        string   `json:"token"`
			IdentityOnly bool     `json:"identity_only"`
			Capabilities []string `json:"capabilities"`
		} `json:"data"`
	}
	require.NoError(h.t, json.Unmarshal(response.body, &result))
	require.NotZero(h.t, result.Data.ID)
	require.NotEmpty(h.t, result.Data.Token)
	require.True(h.t, result.Data.IdentityOnly)
	require.Empty(h.t, result.Data.Capabilities)
	return result.Data.ID, result.Data.Token
}

func (h *identityPGHTTP) auditCount(id uint64, action types.AuditAction) int64 {
	h.t.Helper()
	var count int64
	require.NoError(h.t, h.db.Model(&types.AuditLog{}).
		Where("target_id=? AND action=? AND scope_type='personal_identity' AND tenant_id=0",
			strconv.FormatUint(id, 10), action).Count(&count).Error)
	return count
}

func TestPersonalIdentityKeyPostgresHTTPLifecycleAndDenials(t *testing.T) {
	h := newIdentityPGHTTP(t)
	owner, other := h.token(identityHTTPOwner), h.token(identityHTTPOther)
	id, secret := h.create(identityHTTPOwner)
	path := identityHTTPRoot + "/" + strconv.FormatUint(id, 10)
	for _, route := range []string{identityHTTPRoot, identityHTTPRoot + "/scope-options", path} {
		response := h.call(http.MethodGet, route, owner, nil, nil)
		require.NoError(t, response.err)
		require.Equal(t, 200, response.status)
		require.NotContains(t, string(response.body), secret)
	}
	for _, method := range []string{http.MethodPut, http.MethodPatch} {
		response := h.call(method, path, owner, map[string]any{
			"identity_only": true, "name": "renamed synthetic identity",
			"client_type": "generic", "never_expires": true,
		}, nil)
		require.NoError(t, response.err)
		require.Equal(t, 200, response.status)
	}
	for _, method := range []string{http.MethodPut, http.MethodPatch} {
		response := h.call(method, path, owner, map[string]any{
			"identity_only": true, "name": "forbidden", "capabilities": []string{"retrieve"},
		}, nil)
		require.NoError(t, response.err)
		require.Equal(t, 400, response.status)
	}
	for _, operation := range []struct{ method, suffix string }{
		{http.MethodGet, ""},
		{http.MethodPut, ""},
		{http.MethodPatch, ""},
		{http.MethodPost, "/reveal"},
		{http.MethodPost, "/rotate"},
		{http.MethodDelete, ""},
	} {
		response := h.call(operation.method, path+operation.suffix, other,
			map[string]any{"identity_only": true, "name": "other-owner", "client_type": "generic"}, nil)
		require.NoError(t, response.err)
		require.Equal(t, 404, response.status)
		require.NotContains(t, string(response.body), secret)
	}
	response := h.call(http.MethodPost, path+"/reveal", owner, map[string]any{}, nil)
	require.NoError(t, response.err)
	require.Equal(t, 200, response.status)
	require.Contains(t, string(response.body), secret)
	response = h.call(http.MethodPost, path+"/rotate", owner, map[string]any{}, nil)
	require.NoError(t, response.err)
	require.Equal(t, 200, response.status)
	var rotated struct {
		Data struct{ Token string } `json:"data"`
	}
	require.NoError(t, json.Unmarshal(response.body, &rotated))
	require.NotEmpty(t, rotated.Data.Token)
	require.NotEqual(t, secret, rotated.Data.Token)
	_, err := h.keys.AuthenticateAPIKey(context.Background(), secret)
	require.Error(t, err)
	response = h.call(http.MethodDelete, path, owner, nil, nil)
	require.NoError(t, response.err)
	require.Equal(t, 200, response.status)
	_, err = h.keys.AuthenticateAPIKey(context.Background(), rotated.Data.Token)
	require.Error(t, err)
	for _, suffix := range []string{"/reveal", "/rotate"} {
		response = h.call(http.MethodPost, path+suffix, owner, map[string]any{}, nil)
		require.NoError(t, response.err)
		require.NotEqual(t, 200, response.status)
		require.NotContains(t, string(response.body), rotated.Data.Token)
	}
	var stored types.TenantAPIKey
	require.NoError(t, h.db.Session(&gorm.Session{SkipHooks: true}).First(&stored, id).Error)
	require.NoError(t, stored.ValidatePersonalIdentityKey())
	require.NotNil(t, stored.RevokedAt)
	require.Nil(t, stored.TenantID)
	require.Empty(t, stored.KnowledgeBaseIDs)
	require.EqualValues(t, 1, h.auditCount(id, types.AuditActionUserMCPKeyCreated))
	require.EqualValues(t, 2, h.auditCount(id, types.AuditActionUserMCPKeyUpdated))
	require.EqualValues(t, 1, h.auditCount(id, types.AuditActionUserMCPKeyRotated))
	require.EqualValues(t, 1, h.auditCount(id, types.AuditActionUserMCPKeyRevealed))
	require.EqualValues(t, 1, h.auditCount(id, types.AuditActionUserMCPKeyRevoked))
	response = h.call(http.MethodGet, "/api/v1/identity-fixture/tenant-only", owner, nil, nil)
	require.NoError(t, response.err)
	require.Equal(t, 409, response.status, "key-management exception cannot authorize unrelated tenant APIs")
}

func TestPersonalIdentityKeyPostgresHTTPAuditFailureAndDeletedOwner(t *testing.T) {
	h := newIdentityPGHTTP(t)
	owner := h.token(identityHTTPOwner)
	id, secret := h.create(identityHTTPOwner)
	path := identityHTTPRoot + "/" + strconv.FormatUint(id, 10)
	require.NoError(t, h.db.Exec(`CREATE FUNCTION identity_http_audit_fault() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'synthetic audit fault'; END $$;
CREATE TRIGGER identity_http_audit_fault BEFORE INSERT ON audit_logs
FOR EACH ROW EXECUTE FUNCTION identity_http_audit_fault()`).Error)
	for _, operation := range []struct{ method, path string }{
		{http.MethodGet, identityHTTPRoot},
		{http.MethodGet, path},
		{http.MethodPost, path + "/reveal"},
		{http.MethodPost, path + "/rotate"},
		{http.MethodDelete, path},
	} {
		response := h.call(operation.method, operation.path, owner, map[string]any{}, nil)
		require.NoError(t, response.err)
		require.Equal(t, 503, response.status)
		require.NotContains(t, string(response.body), secret)
	}
	response := h.call(http.MethodPost, identityHTTPRoot, owner, map[string]any{
		"identity_only": true, "name": "failed create", "client_type": "generic", "never_expires": true,
	}, nil)
	require.NoError(t, response.err)
	require.Equal(t, 503, response.status)
	var keyCount int64
	require.NoError(t, h.db.Model(&types.TenantAPIKey{}).Count(&keyCount).Error)
	require.EqualValues(t, 1, keyCount)
	var stored types.TenantAPIKey
	require.NoError(t, h.db.Session(&gorm.Session{SkipHooks: true}).First(&stored, id).Error)
	require.Nil(t, stored.RevokedAt)
	require.NoError(t, h.db.Exec("DROP TRIGGER identity_http_audit_fault ON audit_logs").Error)
	deletedID, deletedSecret := h.create(identityHTTPGone)
	deletedJWT := h.token(identityHTTPGone)
	require.NoError(t, h.db.Model(&types.User{}).Where("id=?", identityHTTPGone).
		UpdateColumn("deleted_at", time.Now().UTC()).Error)
	response = h.call(http.MethodPost, identityHTTPRoot+"/"+strconv.FormatUint(deletedID, 10)+"/reveal",
		deletedJWT, map[string]any{}, nil)
	require.NoError(t, response.err)
	require.Equal(t, 401, response.status, "real JWT/user lookup rejects a soft-deleted owner")
	require.NotContains(t, string(response.body), deletedSecret)
	require.Zero(t, h.auditCount(deletedID, types.AuditActionUserMCPKeyRevealed))
}

func TestPersonalIdentityKeyPostgresHTTPRejectsAPIKeyManagement(t *testing.T) {
	h := newIdentityPGHTTP(t)
	id, identitySecret := h.create(identityHTTPOwner)
	path := identityHTTPRoot + "/" + strconv.FormatUint(id, 10)
	for _, scope := range []types.APIKeyScopeType{types.APIKeyScopeTenant, types.APIKeyScopePlatform} {
		t.Run(string(scope), func(t *testing.T) {
			created, err := h.keys.CreateAPIKey(context.Background(), interfaces.TenantAPIKeyCreateRequest{
				TenantID: 11, ScopeType: scope, Name: "synthetic management denial",
				ClientType: types.MCPClientGeneric, Capabilities: []string{"retrieve"},
			})
			require.NoError(t, err)
			for _, operation := range []struct{ method, path string }{
				{http.MethodGet, identityHTTPRoot},
				{http.MethodPost, identityHTTPRoot},
				{http.MethodGet, path},
				{http.MethodPut, path},
				{http.MethodPatch, path},
				{http.MethodPost, path + "/reveal"},
				{http.MethodPost, path + "/rotate"},
				{http.MethodDelete, path},
			} {
				response := h.call(operation.method, operation.path, "", map[string]any{
					"identity_only": true, "name": "must not mutate", "client_type": "generic",
				}, map[string]string{"X-API-Key": created.Token, "X-Tenant-ID": "11"})
				require.NoError(t, response.err)
				require.Equal(t, http.StatusForbidden, response.status)
				require.NotContains(t, string(response.body), identitySecret)
			}
		})
	}
	// An identity-only credential carries no tenant scope and cannot use the
	// optional-tenant owner-JWT route exception to manage another credential.
	response := h.call(http.MethodPost, path+"/reveal", "", map[string]any{},
		map[string]string{"X-API-Key": identitySecret, "X-Tenant-ID": "11"})
	require.NoError(t, response.err)
	require.Equal(t, http.StatusForbidden, response.status)
	require.NotContains(t, string(response.body), identitySecret)
	require.Zero(t, h.auditCount(id, types.AuditActionUserMCPKeyRevealed))
	var stored types.TenantAPIKey
	require.NoError(t, h.db.Session(&gorm.Session{SkipHooks: true}).First(&stored, id).Error)
	require.Nil(t, stored.RevokedAt)
}

func TestPersonalIdentityKeyPostgresHTTPRevokeRacesRevealAndRotate(t *testing.T) {
	h := newIdentityPGHTTP(t)
	owner := h.token(identityHTTPOwner)
	for _, operation := range []string{"reveal", "rotate"} {
		t.Run(operation, func(t *testing.T) {
			for range 4 {
				id, secret := h.create(identityHTTPOwner)
				path := identityHTTPRoot + "/" + strconv.FormatUint(id, 10)
				start := make(chan struct{})
				revoked, accessed := make(chan identityHTTPResponse, 1), make(chan identityHTTPResponse, 1)
				go func() { <-start; revoked <- h.call(http.MethodDelete, path, owner, nil, nil) }()
				go func() {
					<-start
					accessed <- h.call(http.MethodPost, path+"/"+operation, owner, map[string]any{}, nil)
				}()
				close(start)
				revokeResult, accessResult := <-revoked, <-accessed
				require.NoError(t, revokeResult.err)
				require.NoError(t, accessResult.err)
				require.Equal(t, 200, revokeResult.status)
				var received struct {
					Data struct{ Token string } `json:"data"`
				}
				if accessResult.status == 200 {
					require.NoError(t, json.Unmarshal(accessResult.body, &received))
					require.NotEmpty(t, received.Data.Token)
				} else {
					require.Contains(t, []int{403, 404, 503}, accessResult.status)
					require.NotContains(t, string(accessResult.body), secret)
				}
				_, err := h.keys.AuthenticateAPIKey(context.Background(), secret)
				require.Error(t, err, "old generation is unusable after revoke commits")
				if received.Data.Token != "" {
					_, err = h.keys.AuthenticateAPIKey(context.Background(), received.Data.Token)
					require.Error(t, err, "a racing rotation cannot resurrect the revoked credential")
				}
				action := types.AuditActionUserMCPKeyRevealed
				if operation == "rotate" {
					action = types.AuditActionUserMCPKeyRotated
				}
				expected := int64(0)
				if accessResult.status == 200 {
					expected = 1
				}
				require.Equal(t, expected, h.auditCount(id, action))
				require.EqualValues(t, 1, h.auditCount(id, types.AuditActionUserMCPKeyRevoked))
				late := h.call(http.MethodPost, path+"/"+operation, owner, map[string]any{}, nil)
				require.NoError(t, late.err)
				require.NotEqual(t, 200, late.status, "committed revoke must deny every later access")
				require.Equal(t, expected, h.auditCount(id, action), "denied access has no success audit")
			}
		})
	}
}
