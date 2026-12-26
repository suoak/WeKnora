package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/businessdata"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type accessHTTPPort struct {
	calls   int
	actor   businessdata.AccessAdminPrincipal
	scope   businessdata.AccessGrantScope
	change  businessdata.AccessGrantChange
	err     error
	private bool
}

func (p *accessHTTPPort) Get(ctx context.Context, actor businessdata.AccessAdminPrincipal,
	scope businessdata.AccessGrantScope,
) (businessdata.AccessGrantSnapshot, error) {
	p.calls++
	p.actor, p.scope = actor, scope
	p.private = logger.PrivatePayload(ctx)
	return businessdata.AccessGrantSnapshot{Version: 7}, p.err
}

func (p *accessHTTPPort) Put(_ context.Context, actor businessdata.AccessAdminPrincipal,
	change businessdata.AccessGrantChange,
) (businessdata.AccessGrantSnapshot, error) {
	p.calls++
	p.actor, p.change = actor, change
	return businessdata.AccessGrantSnapshot{AccessGrantSpec: change.Grant, Version: 8}, p.err
}

const accessHTTPValidBody = `{"operation_id":"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa","expected_version":7,` +
	`"purpose":"admin_review","grant":{"scope":{"user_id":"subject","source_id":"source","table_id":"sample"},` +
	`"denied":false,"actions":{"discover":true,"schema":false,"query":false,"count_rows":false},` +
	`"fields":[],"not_before":null,"expires_at":null}}`

func accessHTTPContext(admin bool) context.Context {
	ctx := context.WithValue(context.Background(), types.SystemAdminContextKey, admin)
	ctx = context.WithValue(ctx, types.UserIDContextKey, "actor")
	return types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: "actor"})
}

func accessHTTPRequest(
	ctx context.Context, t *testing.T, h *BusinessDataAccessHandler, method, path, body, media string,
	bearer bool,
) *httptest.ResponseRecorder {
	t.Helper()
	g := gin.New()
	g.GET("/grants", h.GetGrant)
	g.PUT("/grants", h.PutGrant)
	r := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
	r.Header.Set("Content-Type", media)
	if bearer {
		r.Header.Set("Authorization", "Bearer synthetic-verified-by-test-middleware")
	}
	r.Header.Set("X-Is-System-Admin", "true")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

func TestBusinessDataAccessHTTPTrustedActorAndTuple(t *testing.T) {
	p := &accessHTTPPort{}
	h := NewBusinessDataAccessHandler(p)
	w := accessHTTPRequest(
		accessHTTPContext(true), t, h, http.MethodGet, "/grants?user_id=subject&source_id=source&table_id=sample",
		"", "", true)
	require.Equal(t, 200, w.Code)
	require.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
	require.Equal(t, businessdata.AccessAdminPrincipal{UserID: "actor", Kind: "jwt"}, p.actor)
	require.Equal(t, "subject", p.scope.UserID)
	require.True(t, p.private)
	w = accessHTTPRequest(
		accessHTTPContext(true), t, h, http.MethodPut, "/grants", accessHTTPValidBody,
		"application/json; charset=utf-8", true)
	require.Equal(t, 200, w.Code)
	require.Equal(t, int64(7), p.change.ExpectedVersion)
	require.Equal(t, "subject", p.change.Grant.Scope.UserID)
	require.Equal(t, "actor", p.actor.UserID, "actor is not the editable subject")
	var result struct {
		Success bool                             `json:"success"`
		Data    businessdata.AccessGrantSnapshot `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
	require.True(t, result.Success)
	require.Equal(t, int64(8), result.Data.Version)
}

func TestBusinessDataAccessHTTPRefusesUntrustedPrincipals(t *testing.T) {
	for name, ctx := range map[string]context.Context{
		"missing": context.Background(), "ordinary": accessHTTPContext(false),
		"api_key":             types.WithTenantAPIKeyScope(accessHTTPContext(true), types.TenantAPIKeyScope{}),
		"mismatched_identity": context.WithValue(accessHTTPContext(true), types.UserIDContextKey, "other"),
	} {
		t.Run(name, func(t *testing.T) {
			p := &accessHTTPPort{}
			for _, method := range []string{http.MethodGet, http.MethodPut} {
				w := accessHTTPRequest(
					ctx, t, NewBusinessDataAccessHandler(p), method, "/grants",
					accessHTTPValidBody, "application/json", true)
				require.Equal(t, 403, w.Code)
			}
			require.Zero(t, p.calls)
		})
	}
	p := &accessHTTPPort{}
	w := accessHTTPRequest(
		accessHTTPContext(true), t, NewBusinessDataAccessHandler(p), http.MethodPut, "/grants", accessHTTPValidBody,
		"application/json", false)
	require.Equal(t, 403, w.Code, "cookie/ambient context is not a Bearer management session")
	require.Zero(t, p.calls)
}

func TestBusinessDataAccessHTTPStrictRequests(t *testing.T) {
	for name, body := range map[string]string{
		"empty": "", "null": "null", "trailing": accessHTTPValidBody + "{}",
		"actor":     strings.Replace(accessHTTPValidBody, `"purpose":`, `"actor":"forged","purpose":`, 1),
		"duplicate": strings.Replace(accessHTTPValidBody, `"purpose":`, `"purpose":"other","purpose":`, 1),
		"role":      strings.Replace(accessHTTPValidBody, `"actions":`, `"system_admin":true,"actions":`, 1),
		"oversized": strings.Repeat("x", (64<<10)+1),
	} {
		t.Run(name, func(t *testing.T) {
			p := &accessHTTPPort{}
			w := accessHTTPRequest(
				accessHTTPContext(true), t, NewBusinessDataAccessHandler(p), http.MethodPut, "/grants", body,
				"application/json", true)
			if name == "oversized" {
				require.Equal(t, 413, w.Code)
			} else {
				require.Equal(t, 400, w.Code)
			}
			require.Zero(t, p.calls)
		})
	}
	for _, query := range []string{
		"", "?user_id=a&source_id=b", "?user_id=a&source_id=b&table_id=c&sql=x",
		"?user_id=a&user_id=b&source_id=b&table_id=c", "?user_id=%zz&source_id=b&table_id=c",
		"?user_id=a&source_id=b&table_id=" + strings.Repeat("x", 4096),
	} {
		p := &accessHTTPPort{}
		w := accessHTTPRequest(
			accessHTTPContext(true), t, NewBusinessDataAccessHandler(p), http.MethodGet, "/grants"+query,
			"", "", true)
		require.Equal(t, 400, w.Code)
		require.Zero(t, p.calls)
	}
	p := &accessHTTPPort{}
	for _, tc := range []struct {
		path, media string
		status      int
	}{
		{"/grants", "text/plain", 415}, {"/grants?actor=forged", "application/json", 400},
	} {
		w := accessHTTPRequest(
			accessHTTPContext(true), t, NewBusinessDataAccessHandler(p), http.MethodPut, tc.path, accessHTTPValidBody,
			tc.media, true)
		require.Equal(t, tc.status, w.Code)
	}
	require.Zero(t, p.calls)
}

type accessHTTPBrokenBody struct{}

func (accessHTTPBrokenBody) Read([]byte) (int, error) {
	return 0, errors.New("sensitive-reader-canary")
}
func (accessHTTPBrokenBody) Close() error { return nil }

func TestBusinessDataAccessHTTPFixedErrorsAndDisabled(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{&businessdata.AccessGrantConflict{CurrentVersion: 9}, 409, "VERSION_CONFLICT"},
		{&businessdata.Error{Code: businessdata.CodeAuditUnavailable}, 503, "AUDIT_UNAVAILABLE"},
		{&businessdata.Error{Code: businessdata.CodePermissionDenied}, 403, "PERMISSION_DENIED"},
		{errors.New("sensitive-driver-canary"), 503, "COORDINATOR_UNAVAILABLE"},
	} {
		w := accessHTTPRequest(
			accessHTTPContext(true), t, NewBusinessDataAccessHandler(&accessHTTPPort{err: tc.err}), http.MethodPut,
			"/grants", accessHTTPValidBody, "application/json", true)
		require.Equal(t, tc.status, w.Code)
		require.Contains(t, w.Body.String(), tc.code)
		require.NotContains(t, w.Body.String(), "canary")
	}
	w := accessHTTPRequest(
		accessHTTPContext(true), t, NewBusinessDataAccessHandler(nil), http.MethodGet, "/grants",
		"", "", true)
	require.Equal(t, 503, w.Code)
	require.Contains(t, w.Body.String(), "BUSINESS_DATA_DISABLED")
	g := gin.New()
	g.PUT("/grants", NewBusinessDataAccessHandler(&accessHTTPPort{}).PutGrant)
	r := httptest.NewRequest(http.MethodPut, "/grants", nil).WithContext(accessHTTPContext(true))
	r.Body = io.NopCloser(accessHTTPBrokenBody{})
	r.Header.Set("Authorization", "Bearer synthetic")
	r.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	g.ServeHTTP(w, r)
	require.Equal(t, 400, w.Code, "reader failure is not falsely classified as oversize")
	require.NotContains(t, w.Body.String(), "canary")
}
