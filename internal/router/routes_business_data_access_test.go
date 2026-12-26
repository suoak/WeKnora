package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/businessdata"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/handler"
	"github.com/Tencent/WeKnora/internal/middleware"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type accessRoutePort struct{ calls int }

func (p *accessRoutePort) Get(context.Context, businessdata.AccessAdminPrincipal,
	businessdata.AccessGrantScope,
) (businessdata.AccessGrantSnapshot, error) {
	p.calls++
	return businessdata.AccessGrantSnapshot{Version: 1}, nil
}

func (p *accessRoutePort) Put(context.Context, businessdata.AccessAdminPrincipal,
	businessdata.AccessGrantChange,
) (businessdata.AccessGrantSnapshot, error) {
	p.calls++
	return businessdata.AccessGrantSnapshot{Version: 1}, nil
}

func TestBusinessDataAccessRoutesPlatformGuardAndAPIKeys(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, tc := range []struct {
			name       string
			admin, key bool
			scope      types.APIKeyScopeType
			status     int
		}{
			{name: "ordinary", status: 403},
			{name: "admin", admin: true, status: 200},
			{name: "admin_platform_key", admin: true, key: true, scope: types.APIKeyScopePlatform, status: 403},
			{name: "personal_key", admin: true, key: true, scope: types.APIKeyScopeUserMCP, status: 403},
		} {
			t.Run(tc.name+map[bool]string{true: "/rbac_on", false: "/rbac_off"}[enabled], func(t *testing.T) {
				p := &accessRoutePort{}
				g := gin.New()
				g.Use(func(c *gin.Context) {
					ctx := context.WithValue(c.Request.Context(), types.SystemAdminContextKey, tc.admin)
					ctx = context.WithValue(ctx, types.UserIDContextKey, "actor")
					ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: "actor"})
					if tc.key {
						ctx = types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{ScopeType: tc.scope})
					}
					c.Request = c.Request.WithContext(ctx)
				})
				cfg := &config.Config{Tenant: &config.TenantConfig{EnableRBAC: &enabled}}
				RegisterBusinessDataAccessRoutes(g.Group("/api/v1"), handler.NewBusinessDataAccessHandler(p),
					&rbacGuards{cfg: cfg})
				r := httptest.NewRequest(http.MethodGet,
					"/api/v1/system/admin/business-data/grants?user_id=subject&source_id=source&table_id=sample", nil)
				r.Header.Set("Authorization", "Bearer synthetic-server-verified")
				r.Header.Set("X-Is-System-Admin", "true")
				w := httptest.NewRecorder()
				g.ServeHTTP(w, r)
				require.Equal(t, tc.status, w.Code)
				require.Equal(t, map[bool]int{true: 1, false: 0}[tc.status == 200], p.calls)
			})
		}
	}
}

func TestBusinessDataAccessRoutesCookieAndDisabled(t *testing.T) {
	g := gin.New()
	RegisterBusinessDataAccessRoutes(g.Group("/api/v1"), nil, &rbacGuards{})
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		r := httptest.NewRequest(method, "/api/v1/system/admin/business-data/grants", strings.NewReader(`{}`))
		r.AddCookie(&http.Cookie{Name: "access_token", Value: "synthetic-not-authority"})
		r.Header.Set("X-Is-System-Admin", "true")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		require.Equal(t, 403, w.Code)
	}
}

// Authentication itself is exercised locally with real JWT services and the
// existing temporary SQLite app fixture. Grant transactions have separate PG tests.
func TestBusinessDataAccessRoutesVerifiedJWTAndCookieBoundary(t *testing.T) {
	f := newUserMCPHTTPFixture(t)
	require.NoError(t, f.db.Create(&types.Tenant{ID: 11, Name: "synthetic access JWT", Status: "active"}).Error)
	for _, id := range []string{accessHTTPAdmin, accessHTTPSubject} {
		require.NoError(t, f.db.Create(&types.User{
			ID: id, Username: id, Email: id + "@example.invalid",
			PasswordHash: "synthetic", TenantID: 11, IsActive: true, IsSystemAdmin: id == accessHTTPAdmin,
		}).Error)
		require.NoError(t, f.db.Create(&types.TenantMember{
			UserID: id, TenantID: 11,
			Role: types.TenantRoleAdmin, Status: types.TenantMemberStatusActive,
		}).Error)
	}
	members := portalM7Members{documentTestMembers{repo: repository.NewTenantMemberRepository(f.db)}}
	tenants := documentTestTenants{repo: repository.NewTenantRepository(f.db)}
	keys := service.NewTenantAPIKeyService(repository.NewTenantAPIKeyRepository(f.db))
	on := true
	cfg := &config.Config{Tenant: &config.TenantConfig{EnableRBAC: &on}}
	guards := &rbacGuards{cfg: cfg}
	users, ok := f.users.(interfaces.UserService)
	require.True(t, ok)
	r := f.engine.Group("/api/v1", middleware.Auth(tenants, users, members, keys, cfg),
		guards.ensureAPIKeyAuthorizer().Middleware())
	p := &accessRoutePort{}
	RegisterBusinessDataAccessRoutes(r, handler.NewBusinessDataAccessHandler(p), guards)
	admin := f.token(accessHTTPAdmin)
	w := f.request(http.MethodGet, accessHTTPRoot+accessHTTPQuery, admin, nil)
	require.Equal(t, 200, w.Code)
	w = f.request(http.MethodGet, accessHTTPRoot+accessHTTPQuery, f.token(accessHTTPSubject), nil)
	require.Equal(t, 403, w.Code, "a tenant Admin is not platform SystemAdmin")
	w = f.request(http.MethodGet, accessHTTPRoot+accessHTTPQuery, "eyJ.forged-admin-claim", nil)
	require.Equal(t, 401, w.Code)
	request := httptest.NewRequest(http.MethodGet, accessHTTPRoot+accessHTTPQuery, nil)
	request.AddCookie(&http.Cookie{Name: "access_token", Value: admin})
	request.Header.Set("X-Is-System-Admin", "true")
	w = httptest.NewRecorder()
	f.engine.ServeHTTP(w, request)
	require.Equal(t, 401, w.Code)
	key, err := keys.CreateAPIKey(context.Background(), interfaces.TenantAPIKeyCreateRequest{
		TenantID: 11, Name: "synthetic JWT boundary denial", FullAccess: true,
	})
	require.NoError(t, err)
	request = httptest.NewRequest(http.MethodPut, accessHTTPRoot, strings.NewReader(`{}`))
	request.Header.Set("X-API-Key", key.Token)
	request.Header.Set("X-Tenant-ID", "11")
	w = httptest.NewRecorder()
	f.engine.ServeHTTP(w, request)
	require.Equal(t, 403, w.Code)
	require.Equal(t, 1, p.calls, "all denials must stop before the grant port")
}
