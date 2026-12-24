package session

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/middleware"
	"github.com/Tencent/WeKnora/internal/stream"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type conflictWireSessionService struct {
	interfaces.SessionService
	session *types.Session
}

func (s *conflictWireSessionService) GetOwnedSession(context.Context, string) (*types.Session, error) {
	return s.session, nil
}

func (s *conflictWireSessionService) GetSession(context.Context, string) (*types.Session, error) {
	return s.session, nil
}

func (s *conflictWireSessionService) UpdateSessionLastRequestState(
	context.Context, string, *types.SessionLastRequestState,
) error {
	return nil
}

type conflictWireCustomAgentService struct {
	interfaces.CustomAgentService
	agent *types.CustomAgent
}

func (s *conflictWireCustomAgentService) GetAgentByID(context.Context, string) (*types.CustomAgent, error) {
	return s.agent, nil
}

func captureConflictWireFixture(t *testing.T, body string) {
	t.Helper()
	outDir := strings.TrimSpace(os.Getenv("W1_CONFLICT_WIRE_OUT_DIR"))
	if outDir == "" {
		return
	}
	t.Helper()
	require.NoError(t, os.MkdirAll(outDir, 0o755))
	// The workflow uploads these bytes with the source commit/tree and diffs
	// them against the checked-in testdata fixtures.
	name := "get-409.body.json"
	if strings.Contains(t.Name(), "/post") {
		name = "post-409.body.json"
	}
	require.NoError(t, os.WriteFile(
		filepath.Join(outDir, name), []byte(strings.TrimSpace(body)+"\n"), 0o644,
	))
}

func getConflictWireFixture(t *testing.T) (*httptest.ResponseRecorder, string) {
	t.Helper()
	h, ctx, _, _, _, _, _ := scopedStreamFixture(t)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middleware.ErrorHandler(), func(c *gin.Context) {
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	})
	r.GET("/api/v1/sessions/continue-stream/:session_id", h.ContinueStream)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet,
		"/api/v1/sessions/continue-stream/s?message_id=m", nil)
	r.ServeHTTP(w, req)
	return w, w.Body.String()
}

func postConflictWireFixture(t *testing.T) (*httptest.ResponseRecorder, string) {
	t.Helper()
	ctx := webPrincipalContext("user-a", 1, types.TenantRoleOwner)
	memory := stream.NewMemoryStreamManager()
	require.NoError(t, memory.SetLiveRun(ctx, "s", "other-assistant", "other-request"))
	handler := &Handler{
		sessionService: &conflictWireSessionService{
			session: &types.Session{ID: "s", TenantID: 1, UserID: "user-a"},
		},
		streamManager: memory,
		customAgentService: &conflictWireCustomAgentService{agent: &types.CustomAgent{
			ID: "agent-1", Name: "wire-agent", TenantID: 1,
			Config: types.CustomAgentConfig{AgentMode: types.AgentModeSmartReasoning},
		}},
	}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middleware.ErrorHandler(), func(c *gin.Context) {
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	})
	r.POST("/api/v1/agent-chat/:session_id", handler.AgentQA)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agent-chat/s",
		strings.NewReader(`{"query":"question","agent_enabled":true,"agent_id":"agent-1"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w, w.Body.String()
}

func TestW1StreamConflictWireFixturesFromRealProducers(t *testing.T) {
	t.Run("get-continue-stream-scoped-evidence-pending", func(t *testing.T) {
		w, body := getConflictWireFixture(t)
		require.Equal(t, http.StatusConflict, w.Code, body)
		require.Contains(t, w.Header().Get("Content-Type"), "application/json")
		require.NotContains(t, w.Header().Get("Content-Type"), "text/event-stream")
		fixture, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "w1-stream-conflict-get.json"))
		require.NoError(t, err)
		captureConflictWireFixture(t, body)
		require.Equal(t, strings.TrimSpace(string(fixture)), strings.TrimSpace(body),
			"real scopedStreamHTTPError serializer bytes must match checked-in GET fixture")
	})

	t.Run("post-agent-chat-active-turn", func(t *testing.T) {
		w, body := postConflictWireFixture(t)
		require.Equal(t, http.StatusConflict, w.Code, body)
		require.Contains(t, w.Header().Get("Content-Type"), "application/json")
		require.NotContains(t, w.Header().Get("Content-Type"), "text/event-stream")
		fixture, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "w1-stream-conflict-post.json"))
		require.NoError(t, err)
		captureConflictWireFixture(t, body)
		require.Equal(t, strings.TrimSpace(string(fixture)), strings.TrimSpace(body),
			"real ErrorHandler conflict serializer bytes must match checked-in POST fixture")
		require.NotContains(t, body, "other-assistant")
		require.NotContains(t, body, "other-request")
	})
}
