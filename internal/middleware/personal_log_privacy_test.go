package middleware

import (
	"bytes"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestPersonalMCPLoggerNeverPersistsPayloadEvenOnRefusal(t *testing.T) {
	const secret = "SYNTHETIC_PERSONAL_QUERY_KEY_FILE_URL_CANARY"
	var output bytes.Buffer
	logger.SetOutput(&output)
	defer logger.SetOutput(os.Stdout)
	g := gin.New()
	g.ContextWithFallback = true
	g.Use(RequestID(), Logger())
	g.POST("/api/v1/mcp/personal", func(c *gin.Context) {
		body, err := io.ReadAll(c.Request.Body)
		require.NoError(t, err)
		require.Contains(t, string(body), secret)
		require.NotEqual(t, secret, c.GetString("request_id"))
		logger.Errorf(c.Request.Context(), "upstream echoed %s", secret)
		_ = c.Error(fmt.Errorf("tool error %s", secret))
		c.JSON(403, gin.H{"content": secret})
	})
	r := httptest.NewRequest("POST", "/api/v1/mcp/personal?query="+secret, strings.NewReader(`{"query":"`+secret+`"}`))
	r.Header.Set("X-Request-ID", secret)
	r.Header.Set("Authorization", "Bearer "+secret)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	require.Equal(t, 403, w.Code)
	require.NotContains(t, output.String(), secret)
	require.Contains(t, output.String(), "personal MCP request")
}

func TestPersonalMCPPanicDoesNotReturnInternalPaths(t *testing.T) {
	g := gin.New()
	g.ContextWithFallback = true
	g.Use(RequestID(), Logger(), Recovery(), ErrorHandler())
	g.POST("/internal/mcp/isolated/personal", func(_ *gin.Context) {
		panic("SYNTHETIC_PRIVATE_ERROR /home/private secret")
	})
	w := httptest.NewRecorder()
	g.ServeHTTP(w, httptest.NewRequest("POST", "/internal/mcp/isolated/personal", nil))
	require.Equal(t, 500, w.Code)
	require.NotContains(t, w.Body.String(), "SYNTHETIC_PRIVATE_ERROR")
	require.NotContains(t, w.Body.String(), "/home/private")
}

func TestPersonalIdentityKeyPayloadPrivacy(t *testing.T) {
	const secret = "SYNTHETIC_PERSONAL_IDENTITY_SECRET_CANARY"
	var output bytes.Buffer
	logger.SetOutput(&output)
	defer logger.SetOutput(os.Stdout)
	g := gin.New()
	g.ContextWithFallback = true
	g.Use(RequestID(), Logger())
	handle := func(c *gin.Context) {
		require.True(t, logger.PrivatePayload(c.Request.Context()))
		body, err := io.ReadAll(c.Request.Body)
		require.NoError(t, err)
		require.Contains(t, string(body), secret)
		logger.Errorf(c.Request.Context(), "private credential diagnostic %s", secret)
		_ = c.Error(fmt.Errorf("private credential error %s", secret))
		c.JSON(403, gin.H{"token": secret})
	}
	g.POST("/api/v1/mcp/personal", handle)
	g.POST("/api/v1/mcp-api-keys", handle)
	g.POST("/api/v1/mcp-api-keys/:id/reveal", handle)
	g.POST("/api/v1/mcp-api-keys/:id/rotate", handle)
	g.NoRoute(handle)
	for _, path := range []string{
		"/api/v1/mcp/personal", "/api/v1/mcp-api-keys", "/api/v1/mcp-api-keys/1/reveal",
		"/api/v1/mcp-api-keys/1/rotate", "/api/v1/mcp-api-keys/unknown/private",
	} {
		output.Reset()
		r := httptest.NewRequest("POST", path+"?private="+secret, strings.NewReader(`{"token":"`+secret+`"}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+secret)
		r.Header.Set("X-Request-ID", secret)
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		require.Equal(t, 403, w.Code)
		require.Contains(t, w.Body.String(), secret)
		require.NotContains(t, output.String(), secret)
		want, other := "personal_key_management", "go_personal"
		if path == "/api/v1/mcp/personal" {
			want, other = other, want
		}
		require.Contains(t, output.String(), "entry_point")
		require.Contains(t, output.String(), want)
		require.NotContains(t, output.String(), other)
	}
}
