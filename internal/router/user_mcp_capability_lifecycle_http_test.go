package router

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func userMCPHTTPCaps(t *testing.T, h *userMCPHTTPFixture, id uint64) []string {
	t.Helper()
	var row types.TenantAPIKey
	require.NoError(t, h.db.Where("id=?", id).Take(&row).Error)
	return []string(row.Capabilities)
}

func TestUserMCPCapabilityLifecycleHTTP(t *testing.T) {
	h := newUserMCPHTTPFixture(t)
	token := h.token("A")
	scopes := []map[string]any{{"tenant_id": 1, "kb_scope_mode": "all", "knowledge_bases": []any{}}}
	createBody := func(name string, caps []string, preserve bool) map[string]any {
		return map[string]any{
			"name": name, "client_type": "generic", "capabilities": caps,
			"preserve_capabilities": preserve, "tenant_scopes": scopes,
		}
	}
	parseID := func(w *httptest.ResponseRecorder) uint64 {
		var response struct {
			Data struct {
				ID uint64 `json:"id"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
		require.NotZero(t, response.Data.ID)
		return response.Data.ID
	}

	w := h.request(http.MethodPost, "/api/v1/mcp-api-keys", token,
		createBody("delete-only", []string{"retrieve", "delete_content"}, false))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	id := parseID(w)
	require.ElementsMatch(t, []string{"retrieve", "delete_content"}, userMCPHTTPCaps(t, h, id))
	path := fmt.Sprintf("/api/v1/mcp-api-keys/%d", id)

	// Explicit empty replacement is a validation error and leaves the grant unchanged.
	w = h.request(http.MethodPut, path, token, map[string]any{
		"name": "delete-only", "client_type": "generic", "capabilities": []string{},
		"tenant_scopes": scopes,
	})
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "at least one user_mcp capability")
	require.ElementsMatch(t, []string{"retrieve", "delete_content"}, userMCPHTTPCaps(t, h, id))

	// Revoking delete_content keeps the exact remaining retrieve capability.
	w = h.request(http.MethodPut, path, token, map[string]any{
		"name": "delete-revoked", "client_type": "generic", "capabilities": []string{"retrieve"},
		"tenant_scopes": scopes,
	})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, []string{"retrieve"}, userMCPHTTPCaps(t, h, id))

	w = h.request(http.MethodPost, path+"/rotate", token, map[string]any{})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, []string{"retrieve"}, userMCPHTTPCaps(t, h, id))

	// Reconnect create preserves exact revoked capabilities without adding builtins.
	w = h.request(http.MethodPost, "/api/v1/mcp-api-keys", token,
		createBody("reconnected", []string{"retrieve"}, true))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	reconnectedID := parseID(w)
	require.Equal(t, []string{"retrieve"}, userMCPHTTPCaps(t, h, reconnectedID))

	// Ordinary creation keeps historical builtin defaults.
	w = h.request(http.MethodPost, "/api/v1/mcp-api-keys", token,
		createBody("ordinary", []string{"retrieve"}, false))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	ordinaryID := parseID(w)
	require.ElementsMatch(t, []string{"retrieve", "add_content"}, userMCPHTTPCaps(t, h, ordinaryID))

	// Not-found, revoked and unauthenticated updates keep 404/401 mappings.
	w = h.request(http.MethodPut, "/api/v1/mcp-api-keys/999999", token, map[string]any{
		"name": "missing", "client_type": "generic", "capabilities": []string{"retrieve"},
		"tenant_scopes": scopes,
	})
	require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())

	w = h.request(http.MethodPut, path, token, map[string]any{
		"name": "forged", "client_type": "generic", "capabilities": []string{"retrieve"},
		"tenant_scopes": scopes, "preserve_capabilities": true,
	})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, []string{"retrieve"}, userMCPHTTPCaps(t, h, id))
	w = h.request(http.MethodDelete, path, token, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	w = h.request(http.MethodPut, path, token, map[string]any{
		"name": "revived", "client_type": "generic", "capabilities": []string{"retrieve"},
		"tenant_scopes": scopes,
	})
	require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())

	w = h.request(http.MethodPut, fmt.Sprintf("/api/v1/mcp-api-keys/%d", ordinaryID), "",
		map[string]any{"name": "no-auth", "capabilities": []string{"retrieve"}, "tenant_scopes": scopes})
	require.Equal(t, http.StatusUnauthorized, w.Code, w.Body.String())
}
