package handler

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestWebDocumentHTTPAdmissionNeverAcceptsKeyOrUntrustedAuthority(t *testing.T) {
	gin.SetMode(gin.TestMode)
	principal := types.Principal{Type: types.PrincipalWebUser, ID: "reader"}
	web := types.WithPrincipal(context.Background(), principal)
	web = types.WithCaller(web, types.Caller{UserID: "reader", TenantID: 1, Role: types.TenantRoleViewer})
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		body   string
		status int
	}{
		{"anonymous", context.Background(), `{"query":"q","scope":"all","limit":10}`, http.StatusForbidden},
		{"keyed", types.WithTenantAPIKeyScope(web, types.TenantAPIKeyScope{KeyID: 1}), `{}`, http.StatusForbidden},
		{
			"foreign_user", types.WithPrincipal(web, types.Principal{Type: types.PrincipalWebUser, ID: "other"}),
			`{}`, http.StatusForbidden,
		},
		{"tenant_claim", web, `{"query":"q","scope":"all","limit":10,"tenant_id":99}`, http.StatusBadRequest},
		{"selected_empty", web, `{"query":"q","scope":"selected","limit":10}`, http.StatusForbidden},
		{"current_empty", web, `{"query":"q","scope":"current_kb","limit":10}`, http.StatusForbidden},
		{"trailing_json", web, `{"query":"q","scope":"all","limit":10}{}`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := gin.New()
			h := NewWebDocumentSearchHandler(&service.WebDocumentSearchService{})
			router.POST("/knowledge/document-search", h.Search)
			req := httptest.NewRequest(http.MethodPost, "/knowledge/document-search", bytes.NewBufferString(tc.body))
			req = req.WithContext(tc.ctx)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, req)
			require.Equal(t, tc.status, response.Code)
			require.NotContains(t, response.Body.String(), "tenant")
		})
	}
}
