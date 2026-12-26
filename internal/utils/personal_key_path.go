package utils

import (
	"net/http"
	"strconv"
	"strings"
)

// IsPersonalKeyPayloadPath protects credentials on known and rejected suffixes.
func IsPersonalKeyPayloadPath(path string) bool {
	return path == "/api/v1/mcp-api-keys" || strings.HasPrefix(path, "/api/v1/mcp-api-keys/")
}

// IsPersonalKeyIdentityAPI identifies only the exact owner JWT management routes.
func IsPersonalKeyIdentityAPI(path, method string) bool {
	if path == "/api/v1/mcp-api-keys" {
		return method == http.MethodGet || method == http.MethodPost
	}
	if path == "/api/v1/mcp-api-keys/scope-options" {
		return method == http.MethodGet
	}
	if !strings.HasPrefix(path, "/api/v1/mcp-api-keys/") {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(path, "/api/v1/mcp-api-keys/"), "/")
	if len(parts) > 2 || parts[0] == "" {
		return false
	}
	for _, digit := range parts[0] {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	id, err := strconv.ParseUint(parts[0], 10, 64)
	if err != nil || id == 0 {
		return false
	}
	if len(parts) == 2 {
		return method == http.MethodPost && (parts[1] == "rotate" || parts[1] == "reveal")
	}
	return method == http.MethodGet || method == http.MethodPut ||
		method == http.MethodPatch || method == http.MethodDelete
}
