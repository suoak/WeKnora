package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/businessdata"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/handler"
	"github.com/Tencent/WeKnora/internal/middleware"
	"github.com/Tencent/WeKnora/internal/testutil/pgfixtureguard"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

const (
	accessHTTPAdmin   = "55555555-5555-5555-5555-555555555555"
	accessHTTPSubject = "66666666-6666-6666-6666-666666666666"
	accessHTTPRoot    = "/api/v1/system/admin/business-data/grants"
	accessHTTPQuery   = "?user_id=" + accessHTTPSubject + "&source_id=access-http&table_id=sample"
)

type accessPGHTTP struct {
	*userMCPHTTPFixture
	manager *businessdata.PGAdminAccess
	control *businessdata.PGBeginAdmission
	keys    interfaces.TenantAPIKeyService
}

type accessPGHook struct {
	*businessdata.PGAdminAccess
	before func()
}

func (h accessPGHook) Get(ctx context.Context, actor businessdata.AccessAdminPrincipal,
	scope businessdata.AccessGrantScope,
) (businessdata.AccessGrantSnapshot, error) {
	h.before()
	return h.PGAdminAccess.Get(ctx, actor, scope)
}

func (h accessPGHook) Put(ctx context.Context, actor businessdata.AccessAdminPrincipal,
	change businessdata.AccessGrantChange,
) (businessdata.AccessGrantSnapshot, error) {
	h.before()
	return h.PGAdminAccess.Put(ctx, actor, change)
}

// Real JWT/UserService/Gorm/Auth/guards/handler and both real PG management
// transactions run only in an authenticated opt-in private synthetic schema.
func newAccessPGHTTP(t *testing.T, wrap func(*gorm.DB, *businessdata.PGAdminAccess) handler.BusinessDataAccessAdmin,
) *accessPGHTTP {
	t.Helper()
	dsn := os.Getenv("BUSINESSDATA_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("dedicated opt-in synthetic PostgreSQL is not configured")
	}
	operator := map[string]string{}
	for _, name := range pgfixtureguard.OperatorVariables {
		operator[name] = os.Getenv(name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	private, err := pgfixtureguard.OpenPrivate(ctx, dsn, os.Getenv(pgfixtureguard.OptIn), operator)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, private.Close()) })
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: private.DB()}), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent), DisableForeignKeyConstraintWhenMigrating: true,
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&types.Tenant{}, &types.User{}, &types.AuthToken{}, &types.TenantMember{},
		&types.TenantAPIKey{}, &types.APIKeyTenantScope{}, &types.APIKeyKnowledgeBaseScope{}, &types.AuditLog{}))
	raw, err := os.ReadFile(filepath.Join("..", "businessdata", "testdata", "pg_business_data_test_schema.sql"))
	require.NoError(t, err)
	// Real Gorm application identity tables already exist. PostgreSQL17 supplies
	// gen_random_uuid; do not create extensions or touch public/global objects.
	start := strings.Index(string(raw), "CREATE TABLE IF NOT EXISTS business_data_sources")
	require.GreaterOrEqual(t, start, 0)
	require.NoError(t, db.Exec(string(raw[start:])).Error)
	require.NoError(t, db.Create(&types.Tenant{ID: 11, Name: "synthetic access workspace", Status: "active"}).Error)
	for _, id := range []string{accessHTTPAdmin, accessHTTPSubject} {
		require.NoError(t, db.Create(&types.User{
			ID: id, Username: id, Email: id + "@example.invalid",
			PasswordHash: "synthetic-not-password", TenantID: 11, IsActive: true, IsSystemAdmin: id == accessHTTPAdmin,
		}).Error)
		require.NoError(t, db.Create(&types.TenantMember{
			UserID: id, TenantID: 11,
			Role: types.TenantRoleAdmin, Status: types.TenantMemberStatusActive,
		}).Error)
	}
	require.NoError(t, db.Exec(`INSERT INTO business_data_sources
(source_id,logical_id,enabled,host,port,database_name,server_uuid,config_version,catalog_version)
VALUES ('access-http','access_http',false,'127.0.0.1',3306,'synthetic','synthetic-uuid',1,1)`).Error)
	require.NoError(t, db.Exec(`INSERT INTO business_data_tables
(source_id,table_id,physical_name,catalog_version,query_enabled,stable_sort_key)
VALUES ('access-http','sample','sample',1,true,'["id"]')`).Error)
	require.NoError(t, db.Exec(`INSERT INTO business_data_fields
(source_id,table_id,field_id,ordinal,physical_name,mysql_type,nullable,encoding)
VALUES ('access-http','sample','id',1,'id','bigint',false,'string')`).Error)
	pools, err := businessdata.OpenPGPools(ctx, private.ScopedDSN(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pools.Close()) })
	control, err := businessdata.NewPGBeginAdmission(pools, "access-http", nil, nil)
	require.NoError(t, err)
	manager := businessdata.NewPGAdminAccess(pools)
	var port handler.BusinessDataAccessAdmin = manager
	if wrap != nil {
		port = wrap(db, manager)
	}
	t.Setenv("SYSTEM_AES_KEY", "0123456789abcdef0123456789abcdef")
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
	r := g.Group("/api/v1", middleware.Auth(tenants, users, members, keys, cfg),
		guards.ensureAPIKeyAuthorizer().Middleware())
	RegisterBusinessDataAccessRoutes(r, handler.NewBusinessDataAccessHandler(port), guards)
	return &accessPGHTTP{userMCPHTTPFixture: &userMCPHTTPFixture{
		t: t, db: db, engine: g, users: users, tokens: map[string]string{},
	}, manager: manager, control: control, keys: keys}
}

func accessPGChange() businessdata.AccessGrantChange {
	return businessdata.AccessGrantChange{
		OperationID: uuid.NewString(), ExpectedVersion: 0, Purpose: "admin_review",
		Grant: businessdata.AccessGrantSpec{
			Scope: businessdata.AccessGrantScope{
				UserID: accessHTTPSubject, SourceID: "access-http", TableID: "sample",
			}, Actions: businessdata.AccessGrantActions{Discover: true, Schema: true, Query: true},
			Fields: []businessdata.AccessGrantField{{FieldID: "id", Discover: true, Schema: true, Project: true}},
		},
	}
}

func TestPGAdminAccessHTTPLifecycle(t *testing.T) {
	f := newAccessPGHTTP(t, nil)
	token := f.token(accessHTTPAdmin)
	initial := f.request(http.MethodGet, accessHTTPRoot+accessHTTPQuery, token, nil)
	require.Equal(t, 200, initial.Code)
	require.Contains(t, initial.Body.String(), `"version":0`)
	change := accessPGChange()
	for i := 0; i < 2; i++ {
		w := f.request(http.MethodPut, accessHTTPRoot, token, change)
		require.Equal(t, 200, w.Code)
		require.Contains(t, w.Body.String(), `"version":1`)
		require.Contains(t, w.Body.String(), `"subject_live_system_admin":false`)
	}
	var count int64
	require.NoError(t, f.db.Table("business_data_admin_audits").Count(&count).Error)
	require.Equal(t, int64(1), count, "replay must not duplicate audit")
	_, err := businessdata.NewPGSourceConfigs(f.control).LoadGrant(
		context.Background(), accessHTTPSubject, "access-http")
	require.Equal(t, businessdata.CodePermissionDenied, businessdata.CodeOf(err),
		"stored allow never promotes ordinary user")
	changed := change
	changed.Purpose = "changed_purpose"
	w := f.request(http.MethodPut, accessHTTPRoot, token, changed)
	require.Equal(t, 409, w.Code)
	require.Contains(t, w.Body.String(), "VERSION_CONFLICT")
	change.OperationID = uuid.NewString()
	w = f.request(http.MethodPut, accessHTTPRoot, token, change)
	require.Equal(t, 409, w.Code)
	require.Contains(t, w.Body.String(), `"current_version":1`)
	change.ExpectedVersion = 1
	change.Grant.Denied = true
	change.Grant.Actions = businessdata.AccessGrantActions{}
	change.Grant.Fields = nil
	w = f.request(http.MethodPut, accessHTTPRoot, token, change)
	require.Equal(t, 200, w.Code)
	require.Contains(t, w.Body.String(), `"version":2`)
	var enabled bool
	require.NoError(t, f.db.Raw("SELECT enabled FROM business_data_sources WHERE source_id='access-http'").
		Scan(&enabled).Error)
	require.False(t, enabled, "grant configuration does not enable a source")
}

func TestPGAdminAccessHTTPDenials(t *testing.T) {
	f := newAccessPGHTTP(t, nil)
	ordinary := f.token(accessHTTPSubject)
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		path := accessHTTPRoot
		var body any = accessPGChange()
		if method == http.MethodGet {
			path += accessHTTPQuery
			body = nil
		}
		w := f.request(method, path, ordinary, body)
		require.Equal(t, 403, w.Code, "tenant Admin is not platform SystemAdmin")
	}
	key, err := f.keys.CreateAPIKey(context.Background(), interfaces.TenantAPIKeyCreateRequest{
		TenantID: 11, Name: "synthetic access denial", FullAccess: true,
	})
	require.NoError(t, err)
	_, err = f.keys.AuthenticateAPIKey(context.Background(), key.Token)
	require.NoError(t, err, "test credential is valid before route denial")
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		r := httptest.NewRequest(method, accessHTTPRoot+accessHTTPQuery, strings.NewReader(`{}`))
		r.Header.Set("X-API-Key", key.Token)
		r.Header.Set("X-Tenant-ID", "11")
		r.Header.Set("X-Is-System-Admin", "true")
		w := httptest.NewRecorder()
		f.engine.ServeHTTP(w, r)
		require.Equal(t, 403, w.Code)
	}
	r := httptest.NewRequest(http.MethodGet, accessHTTPRoot+accessHTTPQuery, nil)
	r.AddCookie(&http.Cookie{Name: "access_token", Value: f.token(accessHTTPAdmin)})
	r.Header.Set("X-Is-System-Admin", "true")
	w := httptest.NewRecorder()
	f.engine.ServeHTTP(w, r)
	require.Equal(t, 401, w.Code, "ambient cookie is not management authentication")
	w = f.request(http.MethodPut, accessHTTPRoot, "eyJ.synthetic-forged-role", accessPGChange())
	require.Equal(t, 401, w.Code)
}

func TestPGAdminAccessHTTPRevokedOwner(t *testing.T) {
	for _, tc := range []struct {
		name, sql string
		status    int
	}{
		{"demoted", "UPDATE users SET is_system_admin=false WHERE id=?", 403},
		{"disabled", "UPDATE users SET is_active=false WHERE id=?", 401},
		{"deleted", "UPDATE users SET deleted_at=clock_timestamp() WHERE id=?", 401},
		{"revoked_session", "UPDATE auth_tokens SET is_revoked=true WHERE user_id=?", 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAccessPGHTTP(t, nil)
			token := f.token(accessHTTPAdmin)
			require.NoError(t, f.db.Exec(tc.sql, accessHTTPAdmin).Error)
			w := f.request(http.MethodPut, accessHTTPRoot, token, accessPGChange())
			require.Equal(t, tc.status, w.Code)
			var count int64
			require.NoError(t, f.db.Table("business_data_grants").Count(&count).Error)
			require.Zero(t, count)
		})
	}
}

func TestPGAdminAccessHTTPFreshTransactionRole(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		t.Run(method, func(t *testing.T) {
			f := newAccessPGHTTP(t, func(db *gorm.DB, p *businessdata.PGAdminAccess) handler.BusinessDataAccessAdmin {
				return accessPGHook{PGAdminAccess: p, before: func() {
					require.NoError(t, db.Exec("UPDATE users SET is_system_admin=false WHERE id=?",
						accessHTTPAdmin).Error)
				}}
			})
			token := f.token(accessHTTPAdmin)
			path := accessHTTPRoot
			var body any = accessPGChange()
			if method == http.MethodGet {
				path += accessHTTPQuery
				body = nil
			}
			w := f.request(method, path, token, body)
			require.Equal(t, 403, w.Code, "PG tx must reject even if prior JWT middleware admitted admin")
			require.Contains(t, w.Body.String(), "PERMISSION_DENIED")
			require.NotContains(t, w.Body.String(), "sample")
		})
	}
}

func TestPGAdminAccessHTTPAuditRollback(t *testing.T) {
	f := newAccessPGHTTP(t, nil)
	token := f.token(accessHTTPAdmin)
	require.NoError(t, f.db.Exec(`CREATE FUNCTION fail_access_http_audit() RETURNS trigger LANGUAGE plpgsql AS
$$ BEGIN RAISE EXCEPTION 'synthetic audit failure'; END $$;
CREATE TRIGGER fail_access_http_audit BEFORE INSERT ON business_data_admin_audits
FOR EACH ROW EXECUTE FUNCTION fail_access_http_audit()`).Error)
	w := f.request(http.MethodPut, accessHTTPRoot, token, accessPGChange())
	require.Equal(t, 503, w.Code)
	require.Contains(t, w.Body.String(), "AUDIT_UNAVAILABLE")
	require.NotContains(t, w.Body.String(), "synthetic audit failure")
	for _, table := range []string{"business_data_grants", "business_data_field_grants", "business_data_admin_audits"} {
		var count int64
		require.NoError(t, f.db.Table(table).Count(&count).Error)
		require.Zero(t, count, "audit fault must rollback all control-plane writes")
	}
}

func TestPGAdminAccessHTTPConcurrentCAS(t *testing.T) {
	f := newAccessPGHTTP(t, nil)
	token := f.token(accessHTTPAdmin)
	status := make(chan int, 2)
	for i := 0; i < 2; i++ {
		change := accessPGChange()
		encoded, err := json.Marshal(change)
		require.NoError(t, err)
		go func(body []byte) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			r := httptest.NewRequest(http.MethodPut, accessHTTPRoot, strings.NewReader(string(body))).WithContext(ctx)
			r.Header.Set("Authorization", "Bearer "+token)
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			f.engine.ServeHTTP(w, r)
			status <- w.Code
		}(encoded)
	}
	deadline := time.NewTimer(6 * time.Second)
	defer deadline.Stop()
	var results []int
	for len(results) < 2 {
		select {
		case code := <-status:
			results = append(results, code)
		case <-deadline.C:
			t.Fatal("concurrent HTTP CAS did not finish within the fixture budget")
		}
	}
	require.ElementsMatch(t, []int{200, 409}, results)
	var count int64
	require.NoError(t, f.db.Table("business_data_admin_audits").Count(&count).Error)
	require.Equal(t, int64(1), count)
}
