package utils

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPersonalKeyIdentityPathsAreExact(t *testing.T) {
	for _, path := range []string{
		"/api/v1/mcp-api-keys", "/api/v1/mcp-api-keys/scope-options", "/api/v1/mcp-api-keys/123",
	} {
		require.True(t, IsPersonalKeyIdentityAPI(path, "GET"), path)
	}
	for _, suffix := range []string{"123/rotate", "123/reveal"} {
		require.True(t, IsPersonalKeyIdentityAPI("/api/v1/mcp-api-keys/"+suffix, "POST"))
	}
	for _, path := range []string{
		"/api/v1/mcp-api-keys/", "/api/v1/mcp-api-keys/0", "/api/v1/mcp-api-keys/-1",
		"/api/v1/mcp-api-keys/+1", "/api/v1/mcp-api-keys/18446744073709551616",
		"/api/v1/mcp-api-keys/1/rotate/extra", "/api/v1/mcp-api-keys/1/extra",
		"/api/v1/mcp-api-keys/1/", "/api/v1/me/mcp-api-keys", "/api/v1/mcp-api-keys-other",
	} {
		for _, method := range []string{"GET", "POST", "PUT", "PATCH", "DELETE"} {
			require.False(t, IsPersonalKeyIdentityAPI(path, method), "%s %s", method, path)
		}
	}
	require.False(t, IsPersonalKeyIdentityAPI("/api/v1/mcp-api-keys/123", "POST"))
	require.False(t, IsPersonalKeyIdentityAPI("/api/v1/mcp-api-keys/123/reveal", "GET"))
	require.True(t, IsPersonalKeyPayloadPath("/api/v1/mcp-api-keys/invalid/reveal"))
}
