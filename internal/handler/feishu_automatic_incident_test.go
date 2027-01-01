package handler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/feishusafety"
	"github.com/Tencent/WeKnora/internal/feishusynccontrol"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func incidentTestRouter(h *DataSourceHandler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set(types.TenantIDContextKey.String(), uint64(1)) })
	r.GET("/datasources/:id/incident/plan", h.FeishuIncidentPlan)
	r.POST("/datasources/:id/incident/acknowledge", h.FeishuIncidentAcknowledge)
	r.GET("/datasources/:id/incident/promote-plan", h.FeishuIncidentPromotePlan)
	r.POST("/datasources/:id/incident/promote", h.FeishuIncidentPromote)
	r.POST("/datasources/:id/incident/abort", h.FeishuIncidentAbort)
	r.POST("/datasources/:id/incident/recover-held-task", h.FeishuIncidentRecoverHeldTask)
	return r
}

func incidentAdminContext(userID string) context.Context {
	ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(1))
	ctx = context.WithValue(ctx, types.UserIDContextKey, userID)
	ctx = context.WithValue(ctx, types.SystemAdminContextKey, true)
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: userID})
	ctx = types.WithCaller(ctx, types.Caller{TenantID: 1, UserID: userID, Role: types.TenantRoleOwner})
	return ctx
}

func TestFeishuIncidentEndpointsEnforceWebAdminAuthorizationAndKeyRequirement(t *testing.T) {
	endpoints := []struct {
		method, path string
	}{
		{http.MethodGet, "/datasources/source/incident/plan"},
		{http.MethodPost, "/datasources/source/incident/acknowledge"},
		{http.MethodGet, "/datasources/source/incident/promote-plan"},
		{http.MethodPost, "/datasources/source/incident/promote"},
		{http.MethodPost, "/datasources/source/incident/abort"},
		{http.MethodPost, "/datasources/source/incident/recover-held-task"},
	}
	scenarios := []string{
		"ordinary_user",
		"api_key_rejected",
		"api_tenant_principal",
		"mcp_endpoint_principal",
		"principal_mismatch",
		"cross_tenant",
		"private_kb_denied",
		"manager_unconfigured",
	}
	for _, scenario := range scenarios {
		t.Run(scenario, func(t *testing.T) {
			previous := feishusynccontrol.Recovery()
			feishusynccontrol.InstallRecovery(nil)
			t.Cleanup(func() { feishusynccontrol.InstallRecovery(previous) })
			for _, ep := range endpoints {
				sourceCalls := 0
				svc := &stubDataSourceService{
					getDataSource: func(context.Context, string) (*types.DataSource, error) {
						sourceCalls++
						return &types.DataSource{ID: "source", KnowledgeBaseID: "kb"}, nil
					},
				}
				kbs := &stubKBServiceForDS{getByID: func(context.Context, string) (*types.KnowledgeBase, error) {
					if scenario == "private_kb_denied" {
						return nil, types.ErrPrivateKnowledgeBase
					}
					tenant := uint64(1)
					if scenario == "cross_tenant" {
						tenant = 2
					}
					return &types.KnowledgeBase{ID: "kb", TenantID: tenant}, nil
				}}
				r := incidentTestRouter(NewDataSourceHandler(svc, kbs))
				ctx := incidentAdminContext("operator")
				switch scenario {
				case "ordinary_user":
					ctx = context.WithValue(ctx, types.SystemAdminContextKey, false)
				case "api_key_rejected":
					ctx = types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{KeyID: 7})
				case "api_tenant_principal":
					ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalAPITenant, ID: "1:7"})
				case "mcp_endpoint_principal":
					ctx = types.WithPrincipal(ctx, types.MCPEndpointPrincipal(1, "ep-1"))
				case "principal_mismatch":
					ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: "other"})
				}
				w := httptest.NewRecorder()
				req := httptest.NewRequest(ep.method, ep.path, bytes.NewBufferString(`{}`)).WithContext(ctx)
				r.ServeHTTP(w, req)
				switch scenario {
				case "manager_unconfigured":
					require.Equal(t, http.StatusServiceUnavailable, w.Code, ep.path)
					require.Contains(t, w.Body.String(), "incident_recovery_not_configured")
				case "private_kb_denied":
					require.Equal(t, http.StatusNotFound, w.Code, ep.path)
				default:
					require.Equal(t, http.StatusForbidden, w.Code, ep.path)
					if scenario != "cross_tenant" {
						require.Zero(t, sourceCalls, ep.path)
					}
				}
			}
		})
	}
}

func TestDecodeStrictIncidentJSONRejectsUnknownFieldsTrailingAndOversizedBody(t *testing.T) {
	type payload struct {
		Plan struct {
			SourceID string `json:"source_id"`
		} `json:"plan"`
	}
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"valid", `{"plan":{"source_id":"source"}}`, true},
		{"unknown_field", `{"plan":{"source_id":"source"},"extra":true}`, false},
		{"trailing_token", `{"plan":{"source_id":"source"}}{"trailing":1}`, false},
		{"empty", ``, false},
		{"oversized", fmt.Sprintf(`{"plan":{"source_id":"%s"}}`, strings.Repeat("a", 65<<10)), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(tc.body))
			var dst payload
			err := decodeStrictIncidentJSON(c, &dst)
			if tc.want {
				require.NoError(t, err)
				require.Equal(t, "source", dst.Plan.SourceID)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestAutomaticIncidentFailureMapsFixedCodesWithoutLeakingSecrets(t *testing.T) {
	secret := "postgres://user:secret@db/weknora?token=private"
	cases := []struct {
		name   string
		cause  error
		status int
		code   string
	}{
		{
			"rejected",
			fmt.Errorf("%w: %s", feishusynccontrol.ErrRecoveryRejected, secret),
			409,
			"incident_authorization_rejected",
		},
		{
			"stopped",
			fmt.Errorf("%w: %s", feishusynccontrol.ErrNormalQueueStopped, secret),
			409,
			"incident_stop_preserved",
		},
		{"not_ready", fmt.Errorf("%w: %s", feishusynccontrol.ErrNotReady, secret), 409, "incident_not_ready"},
		{"dependency", errors.New(secret), 503, "incident_dependency_unavailable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			automaticIncidentFailure(c, tc.cause)
			require.Equal(t, tc.status, w.Code)
			require.Contains(t, w.Body.String(), tc.code)
			require.Contains(t, w.Body.String(), `"state_change_confirmed":false`)
			require.NotContains(t, w.Body.String(), "secret")
			require.NotContains(t, w.Body.String(), "postgres://")
		})
	}
}

type stubAutomaticSourceKeyScopes struct{}

func (stubAutomaticSourceKeyScopes) GetUserMCPTenantScope(
	context.Context, uint64, uint64,
) (*types.APIKeyTenantScope, error) {
	return nil, nil
}

func TestFeishuIncidentManagedWithoutPublicKeyBlocksSignEndpointsButAllowsAbort(t *testing.T) {
	previous := feishusynccontrol.Recovery()
	t.Cleanup(func() { feishusynccontrol.InstallRecovery(previous) })
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0"})
	t.Cleanup(func() { _ = client.Close() })
	cfg := feishusafety.DefaultConfig()
	cfg.Namespace = "handler-no-key-test"
	guard, err := feishusafety.New(client, cfg)
	require.NoError(t, err)
	ctrl, err := feishusynccontrol.New(
		client,
		guard,
		feishusynccontrol.Config{
			WorkerID:          "handler-test-worker:1",
			Scope:             "all",
			SourceSHA:         strings.Repeat("a", 40),
			Maintenance:       1,
			Automatic:         true,
			AutomaticService:  true,
			DedicatedSyncLane: true,
		},
		func(context.Context) error { return nil },
		func(feishusynccontrol.Event) error { return nil },
	)
	require.NoError(t, err)
	db := &gorm.DB{Config: &gorm.Config{Dialector: postgres.Open("")}}
	manager, err := feishusynccontrol.NewAutomaticServiceManager(ctrl, db, stubAutomaticSourceKeyScopes{})
	require.NoError(t, err)
	require.True(t, manager.AutomaticServiceManaged())
	require.False(t, manager.IncidentVerificationAvailable())
	feishusynccontrol.InstallRecovery(manager)
	svc := &stubDataSourceService{
		getDataSource: func(context.Context, string) (*types.DataSource, error) {
			return &types.DataSource{ID: "non-target-source", KnowledgeBaseID: "kb"}, nil
		},
	}
	kbs := &stubKBServiceForDS{getByID: func(context.Context, string) (*types.KnowledgeBase, error) {
		return &types.KnowledgeBase{ID: "kb", TenantID: 1}, nil
	}}
	r := incidentTestRouter(NewDataSourceHandler(svc, kbs))
	ctx := incidentAdminContext("operator")
	for _, ep := range []struct{ method, path string }{
		{http.MethodGet, "/datasources/non-target-source/incident/plan"},
		{http.MethodPost, "/datasources/non-target-source/incident/acknowledge"},
		{http.MethodGet, "/datasources/non-target-source/incident/promote-plan"},
		{http.MethodPost, "/datasources/non-target-source/incident/promote"},
		{http.MethodPost, "/datasources/non-target-source/incident/recover-held-task"},
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(ep.method, ep.path, bytes.NewBufferString(`{}`)).WithContext(ctx)
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusServiceUnavailable, w.Code, ep.path)
		require.Contains(t, w.Body.String(), "incident_verification_key_unavailable", ep.path)
	}
	// Abort must NOT require the verification public key; it proceeds past
	// automaticIncidentActor into AbortIncidentCanary (rejected here as non-target).
	w := httptest.NewRecorder()
	req := httptest.NewRequest(
		http.MethodPost, "/datasources/non-target-source/incident/abort", bytes.NewBufferString(`{}`),
	).WithContext(ctx)
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusConflict, w.Code)
	require.Contains(t, w.Body.String(), "incident_authorization_rejected")
	require.NotContains(t, w.Body.String(), "incident_verification_key_unavailable")
}

func TestArchivedHeldTaskHTTPContract(t *testing.T) {
	for _, test := range []struct {
		name, body    string
		cause         error
		status, calls int
		contains      string
	}{
		{"path_mismatch", `{"source_id":"other","tenant_id":1}`, nil, 400, 0, "invalid_archived_held_task_request"},
		{"tenant_mismatch", `{"source_id":"source","tenant_id":2}`, nil, 400, 0, "invalid_archived_held_task_request"},
		{
			"unknown_field", `{"source_id":"source","tenant_id":1,"extra":true}`, nil, 400, 0,
			"invalid_archived_held_task_request",
		},
		{
			"missing", `{"source_id":"source","tenant_id":1}`, feishusynccontrol.ErrArchivedHeldTaskMissing,
			409, 1, `"retry_allowed":false`,
		},
		{
			"ambiguous", `{"source_id":"source","tenant_id":1}`,
			errors.Join(feishusynccontrol.ErrArchivedHeldTaskLookupRequired, errors.New("private failure detail")),
			409, 1, `"retry_allowed":false`,
		},
		{"queued", `{"source_id":"source","tenant_id":1}`, nil, 202, 1, `"business_complete":false`},
	} {
		t.Run(test.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			router := gin.New()
			calls := 0
			router.POST("/:id", func(c *gin.Context) {
				executeArchivedHeldTaskRequest(c, 1, func(feishusynccontrol.ArchivedHeldTask) error {
					calls++
					return test.cause
				})
			})
			response := httptest.NewRecorder()
			router.ServeHTTP(response,
				httptest.NewRequest(http.MethodPost, "/source", bytes.NewBufferString(test.body)),
			)
			require.Equal(t, test.status, response.Code)
			require.Equal(t, test.calls, calls)
			require.Contains(t, response.Body.String(), test.contains)
			require.NotContains(t, response.Body.String(), "private failure detail")
		})
	}
}
