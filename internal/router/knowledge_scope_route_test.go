package router

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/Tencent/WeKnora/internal/handler"
	sessionhandler "github.com/Tencent/WeKnora/internal/handler/session"
	"github.com/gin-gonic/gin"
)

// TestKnowledgeScopeCatalogRouteIsWebOnlyAndStatic verifies two properties of
// GET /sessions/knowledge-scope/catalog that are easy to break silently:
//
//  1. gin's GET radix tree resolves the literal path to the catalog template,
//     never to /:id. gin prefers the static prefix, so registering the literal
//     segment before or after /:id is safe — but a future rename is not.
//  2. The route is absent from the API-key policy table, so the default-deny
//     gate rejects API keys. Cross-workspace membership metadata is a direct
//     Web-user surface.
func TestKnowledgeScopeCatalogRouteIsWebOnlyAndStatic(t *testing.T) {
	gin.SetMode(gin.TestMode)
	g := &rbacGuards{}
	engine := gin.New()

	// Capture the matched template before the real handlers run: the session
	// handlers would panic on a zero-value Handler, and the template is all
	// this test needs.
	var mu sync.Mutex
	matched := map[string]string{}
	engine.Use(func(c *gin.Context) {
		mu.Lock()
		matched[c.Request.URL.Path] = c.FullPath()
		mu.Unlock()
		c.AbortWithStatus(http.StatusNoContent)
	})

	RegisterSessionRoutes(engine.Group("/api/v1"), &sessionhandler.Handler{}, &handler.MessageSuggestionHandler{}, g)

	if _, ok := g.apiKeyAuthorizer.Lookup(http.MethodGet, "/api/v1/sessions/knowledge-scope/catalog"); ok {
		t.Fatal("knowledge scope catalog must remain default-deny for API keys")
	}

	for path, want := range map[string]string{
		"/api/v1/sessions/knowledge-scope/catalog": "/api/v1/sessions/knowledge-scope/catalog",
		"/api/v1/sessions/session-1":               "/api/v1/sessions/:id",
	} {
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))

		mu.Lock()
		got := matched[path]
		mu.Unlock()
		if got != want {
			t.Fatalf("%s matched %q, want %q", path, got, want)
		}
	}
}
