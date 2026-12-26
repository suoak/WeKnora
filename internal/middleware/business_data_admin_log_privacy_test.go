package middleware_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/businessdata"
	"github.com/Tencent/WeKnora/internal/handler"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/middleware"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const adminPrivacyRoot = "/api/v1/system/admin/business-data"

type adminPrivacyBody struct {
	io.ReadCloser
	reads int
}

func (b *adminPrivacyBody) Read(p []byte) (int, error) {
	b.reads++
	return b.ReadCloser.Read(p)
}

type adminPrivacyUsers struct {
	interfaces.UserService
	admin, invalid bool
	marker         string
}

func (u adminPrivacyUsers) ValidateToken(ctx context.Context, token string) (*types.User, uint64, error) {
	// Exercise the real Auth diagnostic path, including an upstream error
	// containing the opaque token, a full URL and scope-like private values.
	if u.invalid {
		return nil, 0, fmt.Errorf("%s upstream https://example.invalid/?subject=%s token=%s", u.marker, u.marker, token)
	}
	logger.Infof(ctx, "identity diagnostic %s", u.marker)
	return &types.User{ID: u.marker, IsActive: true, IsSystemAdmin: u.admin}, 0, nil
}

type adminPrivacyKeys struct{ interfaces.TenantAPIKeyService }

func (adminPrivacyKeys) AuthenticateAPIKey(context.Context, string) (*types.TenantAPIKey, error) {
	return &types.TenantAPIKey{ID: 73, ScopeType: types.APIKeyScopePlatform}, nil
}

type adminPrivacyPort struct{ calls int }

func (p *adminPrivacyPort) Get(ctx context.Context, _ businessdata.AccessAdminPrincipal,
	scope businessdata.AccessGrantScope,
) (businessdata.AccessGrantSnapshot, error) {
	p.calls++
	logger.Infof(ctx, "grant diagnostic %s", scope.SourceID)
	return businessdata.AccessGrantSnapshot{
		AccessGrantSpec: businessdata.AccessGrantSpec{Scope: scope}, Version: 7,
	}, nil
}

func (p *adminPrivacyPort) Put(ctx context.Context, _ businessdata.AccessAdminPrincipal,
	change businessdata.AccessGrantChange,
) (businessdata.AccessGrantSnapshot, error) {
	p.calls++
	logger.Infof(ctx, "grant diagnostic %s", change.Purpose)
	return businessdata.AccessGrantSnapshot{AccessGrantSpec: change.Grant, Version: 8}, nil
}

func TestBusinessDataAdminPrivacyRealAuthenticationChain(t *testing.T) {
	var output bytes.Buffer
	logger.SetOutput(&output)
	defer logger.SetOutput(os.Stdout)
	for _, tc := range []struct {
		name, method, identity string
		status                 int
		parseError, noGate     bool
	}{
		{name: "get_success", method: "GET", identity: "admin", status: 200},
		{name: "put_success", method: "PUT", identity: "admin", status: 200},
		{name: "get_parse_error", method: "GET", identity: "admin", parseError: true, status: 400},
		{name: "put_parse_error", method: "PUT", identity: "admin", parseError: true, status: 400},
		{name: "invalid_identity", method: "PUT", identity: "invalid", status: 401},
		{name: "missing_identity", method: "GET", status: 401},
		{name: "api_key_route_gate", method: "PUT", identity: "key", status: 403},
		{name: "api_key_explicit_deny", method: "PUT", identity: "key", noGate: true, status: 403},
		{name: "non_admin", method: "GET", identity: "ordinary", status: 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marker := "synthetic_private_" + tc.name
			body := `{"operation_id":"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa","expected_version":7,` +
				`"purpose":"` + marker + `","grant":{"scope":{"user_id":"subject","source_id":"` + marker +
				`","table_id":"sample"},"denied":false,"actions":{"discover":true,"schema":false,` +
				`"query":false,"count_rows":false},"fields":[],"not_before":null,"expires_at":null}}`
			path := adminPrivacyRoot + "/grants"
			if tc.method == "GET" {
				path += "?user_id=subject&source_id=" + marker + "&table_id=sample"
			}
			if tc.parseError {
				if tc.method == "PUT" {
					body = `{"purpose":"` + marker + `"`
				} else {
					path += "&user_id=" + marker
				}
			}
			serve := func(private bool) (*httptest.ResponseRecorder, int) {
				p := &adminPrivacyPort{}
				g := gin.New()
				g.ContextWithFallback = true
				tracked := &adminPrivacyBody{ReadCloser: io.NopCloser(strings.NewReader(body))}
				if private {
					g.Use(middleware.RequestID(), middleware.Logger())
					g.Use(func(c *gin.Context) {
						require.True(t, logger.PrivatePayload(c.Request.Context()), "before Auth")
						require.True(t, logger.PrivatePayload(c), "Gin context propagation")
						require.Zero(t, tracked.reads, "must not inspect bodies before authentication")
						require.Same(t, tracked, c.Request.Body)
						require.NotContains(t, fmt.Sprintf("%T", c.Writer), "loggerResponseBodyWriter")
						id := c.GetHeader("X-Request-ID")
						require.Equal(t, marker+"_request_id", id, "input headers remain available to Auth")
						generated := c.Writer.Header().Get("X-Request-ID")
						_, err := uuid.Parse(generated)
						require.NoError(t, err)
						require.NotEqual(t, id, generated)
						contextID, ok := types.RequestIDFromContext(c.Request.Context())
						require.True(t, ok)
						require.Equal(t, generated, contextID)
						c.Next()
					})
				}
				g.Use(middleware.Auth(nil, adminPrivacyUsers{
					admin:   tc.identity == "admin",
					invalid: tc.identity == "invalid", marker: marker,
				}, nil, adminPrivacyKeys{}, nil))
				if !tc.noGate {
					g.Use(middleware.NewAPIKeyRouteAuthorizer().Middleware())
				}
				g.Use(middleware.DenyAPIKeyPrincipal(), middleware.RequireSystemAdmin(nil))
				h := handler.NewBusinessDataAccessHandler(p)
				g.GET(adminPrivacyRoot+"/grants", h.GetGrant)
				g.PUT(adminPrivacyRoot+"/grants", h.PutGrant)
				r := httptest.NewRequest(tc.method, "https://example.invalid"+path, tracked)
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("X-Request-ID", marker+"_request_id")
				if tc.identity == "key" {
					r.Header.Set("X-API-Key", marker+"_key")
				} else if tc.identity != "" {
					r.Header.Set("Authorization", "Bearer "+marker+"_token")
				}
				w := httptest.NewRecorder()
				g.ServeHTTP(w, r)
				if private && tc.status != 200 && tc.status != 400 {
					require.Zero(t, tracked.reads, "outer refusals must never consume the payload")
				}
				return w, p.calls
			}
			// Reference omits only diagnostics middleware: compare exact public
			// status/body and service calls, not a weakened reimplementation.
			reference, referenceCalls := serve(false)
			output.Reset()
			actual, calls := serve(true)
			require.Equal(t, tc.status, actual.Code)
			require.Equal(t, reference.Code, actual.Code)
			require.Equal(t, reference.Body.String(), actual.Body.String())
			require.Equal(t, referenceCalls, calls)
			require.NotContains(t, output.String(), marker)
			for _, forbidden := range []string{
				"example.invalid", "request_body", "response_body", "source_id", "?user_id=",
			} {
				require.NotContains(t, output.String(), forbidden)
			}
			require.Contains(t, output.String(), "business_data_admin")
			require.Contains(t, output.String(), actual.Header().Get("X-Request-ID"))
		})
	}
}

func TestBusinessDataAdminPrivacyPathBoundaryAndIndependentMiddleware(t *testing.T) {
	var output bytes.Buffer
	logger.SetOutput(&output)
	defer logger.SetOutput(os.Stdout)
	for _, mode := range []string{"both", "request_id_only", "logger_only"} {
		for _, suffix := range []string{"", "/", "/grants", "/unknown/private_suffix", "-other", "base"} {
			t.Run(mode+suffix, func(t *testing.T) {
				output.Reset()
				private := suffix == "" || strings.HasPrefix(suffix, "/")
				const marker = "synthetic_unique_path_body_query_response"
				g := gin.New()
				g.ContextWithFallback = true
				if mode != "logger_only" {
					g.Use(middleware.RequestID())
				}
				if mode != "request_id_only" {
					g.Use(middleware.Logger())
				}
				body := &adminPrivacyBody{ReadCloser: io.NopCloser(strings.NewReader(`{"purpose":"` + marker + `"}`))}
				g.NoRoute(func(c *gin.Context) {
					require.Equal(t, private, logger.PrivatePayload(c.Request.Context()))
					if private {
						require.Zero(t, body.reads)
						require.Same(t, body, c.Request.Body)
						require.NotContains(t, fmt.Sprintf("%T", c.Writer), "loggerResponseBodyWriter")
					}
					got, err := io.ReadAll(c.Request.Body)
					require.NoError(t, err)
					require.Equal(t, `{"purpose":"`+marker+`"}`, string(got))
					logger.Errorf(c.Request.Context(), "refused URL=%s body=%s", c.Request.URL.String(), got)
					logger.Errorf(c, "Gin diagnostic %s", marker)
					_ = c.Error(fmt.Errorf("refused %s", marker))
					c.JSON(403, gin.H{"unchanged": marker})
				})
				r := httptest.NewRequest(http.MethodPut,
					"https://example.invalid"+adminPrivacyRoot+suffix+"?scope="+marker, body)
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("X-Request-ID", marker)
				w := httptest.NewRecorder()
				g.ServeHTTP(w, r)
				require.Equal(t, 403, w.Code)
				require.JSONEq(t, `{"unchanged":"`+marker+`"}`, w.Body.String())
				if private {
					require.NotContains(t, output.String(), marker)
					require.NotContains(t, output.String(), "example.invalid")
					require.NotContains(t, output.String(), "private_suffix")
				} else {
					require.Contains(t, output.String(), marker, "adjacent paths retain ordinary diagnostics")
				}
			})
		}
	}
}

func TestBusinessDataAdminPrivacyOuterRefusalDiagnostics(t *testing.T) {
	var output bytes.Buffer
	logger.SetOutput(&output)
	defer logger.SetOutput(os.Stdout)
	for _, invalid := range []bool{true, false} {
		t.Run(fmt.Sprintf("invalid_identity_%v", invalid), func(t *testing.T) {
			output.Reset()
			const marker = "synthetic_outer_refusal_diagnostic_canary"
			g := gin.New()
			g.ContextWithFallback = true
			g.Use(middleware.RequestID(), middleware.Logger(),
				middleware.Auth(nil, adminPrivacyUsers{invalid: invalid, marker: marker}, nil, nil, nil),
				middleware.DenyAPIKeyPrincipal(), middleware.RequireSystemAdmin(nil))
			g.PUT(adminPrivacyRoot+"/grants", func(c *gin.Context) {
				t.Error("refused identity reached handler")
				c.Status(204)
			})
			r := httptest.NewRequest(http.MethodPut,
				"https://example.invalid"+adminPrivacyRoot+"/grants?subject="+marker,
				strings.NewReader(`{"purpose":"`+marker+`"}`))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Authorization", "Bearer "+marker)
			r.Header.Set("X-Request-ID", marker)
			w := httptest.NewRecorder()
			g.ServeHTTP(w, r)
			expected := http.StatusForbidden
			if invalid {
				expected = http.StatusUnauthorized
			}
			require.Equal(t, expected, w.Code)
			// No pre-Auth assertion short-circuits this chain: the old Logger
			// reaches both real refusal log sites and fails this canary check.
			require.NotContains(t, output.String(), marker)
			require.Contains(t, output.String(), "business_data_admin")
		})
	}
}
