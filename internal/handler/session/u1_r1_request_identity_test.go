package session

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestU1R1ParseQARequestRetainsRawIdentity(t *testing.T) {
	raw := "client\tidentifier"
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/sessions/s/agent", strings.NewReader(`{"query":"q"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), types.RequestIDContextKey, raw))
	c.Set(types.RequestIDContextKey.String(), raw)
	c.Params = gin.Params{{Key: "session_id", Value: "s"}}
	h := &Handler{sessionService: &steerOwnedSessionStub{}}
	req, _, err := h.parseQARequest(c, "u1-fixture")
	require.NoError(t, err)
	require.Equal(t, raw, req.requestID)
	require.Equal(t, raw, req.assistantMessage.RequestID)
	id, ok := types.RequestIDFromContext(req.ctx)
	require.True(t, ok)
	require.Equal(t, raw, id)
}

func TestU1R1ScopedSteerRefreshRetainsNewRequestIdentity(t *testing.T) {
	h, _ := webScopeFixture()
	ctx := context.WithValue(webPrincipalContext("user-a",
		1,
		types.TenantRoleOwner),
		types.RequestIDContextKey,
		"req-A")
	// claimNextSteerFollowUp must pass the newly bound context into the real
	// scope refresh, which derives a fresh grant context from its argument.
	follow := &qaRequestContext{
		ctx: context.WithValue(ctx,
			types.RequestIDContextKey,
			"req-B"),
		requestID: "req-B",
		knowledgeScope: &types.KnowledgeScope{
			Mode: types.KnowledgeScopeModeCurrentWorkspace,
		},
	}
	require.NoError(t, h.refreshSteerKnowledgeScope(follow.ctx, follow, map[string]interface{}{}))
	id, ok := types.RequestIDFromContext(follow.ctx)
	require.True(t, ok)
	require.Equal(t, follow.requestID, id)
}
