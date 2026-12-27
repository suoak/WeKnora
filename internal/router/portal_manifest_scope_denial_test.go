//go:build prb_manifest_postgres

package router

import (
	"net/http"
	"testing"
)

func prbScopeDenialFailure(status int, body []byte) string {
	if status != http.StatusForbidden {
		return "status"
	}
	if string(body) != "personal MCP denied\n" {
		return "body"
	}
	return ""
}

func TestPortalManifestScopeDenial(t *testing.T) {
	const neutral = "personal MCP denied\n"
	for _, tc := range []struct {
		status int
		body   string
		want   string
	}{
		{403, neutral, ""},
		{0, "", "status"},
		{200, neutral, "status"},
		{200, "{\"result\":{\"isError\":true}}", "status"},
		{401, neutral, "status"},
		{429, neutral, "status"},
		{504, neutral, "status"},
		{403, "", "body"},
		{403, "personal MCP denied", "body"},
		{403, "personal MCP denied\r\n", "body"},
		{403, "personal MCP Denied\n", "body"},
		{403, neutral + "FORBIDDEN_HTTP_CANARY", "body"},
		{403, "HTTP_BODY_1" + neutral, "body"},
		{403, neutral + "{\"result\":{}}", "body"},
	} {
		if stage := prbScopeDenialFailure(tc.status, []byte(tc.body)); stage != tc.want {
			t.Fatalf("status=%d stage=contract", tc.status)
		}
	}
}
