package router

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/mcpserver"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type sharedRouteKeyLookup struct {
	interfaces.TenantAPIKeyService
	key              *types.TenantAPIKey
	lookups, touches int
}

func (s *sharedRouteKeyLookup) AuthenticateAPIKey(_ context.Context, token string) (*types.TenantAPIKey, error) {
	s.lookups++
	if token != "synthetic-identity" {
		return nil, nil
	}
	return s.key, nil
}
func (s *sharedRouteKeyLookup) RecordAPIKeyUsed(uint64) { s.touches++ }

type sharedRouteUserLookup struct {
	interfaces.UserService
	user    *types.User
	lookups int
}

func (s *sharedRouteUserLookup) GetUserByID(context.Context, string) (*types.User, error) {
	s.lookups++
	return s.user, nil
}

func TestPersonalSharedPureIdentityCannotUseKnowledge(t *testing.T) {
	owner := "identity-user"
	hash := sha256.Sum256([]byte("synthetic-identity"))
	keys := &sharedRouteKeyLookup{key: &types.TenantAPIKey{
		ID: 7, OwnerUserID: &owner,
		ScopeType: types.APIKeyScopeUserMCP, KeyHash: hex.EncodeToString(hash[:]), Capabilities: types.StringArray{},
	}}
	users := &sharedRouteUserLookup{user: &types.User{ID: owner, IsActive: true}}
	cfg := &config.Config{PersonalMCP: &config.PersonalMCPConfig{Enabled: true, PolicyReference: "synthetic"}}
	personal := mcpserver.NewConfiguredPersonalServer(cfg, &service.PortalMCPKnowledge{})
	srv := mcpserver.ConfigurePersonalFamilies(personal, cfg, nil, true)
	router := gin.New()
	RegisterPersonalMCPRoutes(router, srv, nil, users, nil, keys, cfg)
	call := func(body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/api/v1/mcp/personal", strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer synthetic-identity")
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}
	response := call(`{"jsonrpc":"2.0","id":1,"method":"initialize",` +
		`"params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"synthetic","version":"1"}}}`)
	require.Equal(t, http.StatusOK, response.Code)
	response = call(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), `"tools":[]`)
	response = call(`{"jsonrpc":"2.0","id":3,"method":"tools/call",` +
		`"params":{"name":"read_document","arguments":{"knowledge_id":"private"}}}`)
	require.Equal(t, http.StatusUnauthorized, response.Code, "identity did not acquire retrieve or a workspace")
	require.Equal(t, 3, keys.lookups, "one opaque-key authentication per request")
	require.Equal(t, 3, keys.touches, "one throttled last_used touch per valid request")
	require.Equal(t, 3, users.lookups)
	now := time.Now()
	keys.key.RevokedAt = &now
	response = call(`{"jsonrpc":"2.0","id":4,"method":"tools/list"}`)
	require.Equal(t, http.StatusUnauthorized, response.Code)
	require.Equal(t, 3, keys.touches, "revoked key must not be touched")
}
