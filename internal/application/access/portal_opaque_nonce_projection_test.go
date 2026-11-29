package access

import (
	"strings"
	"testing"
)

func TestPortalTechnicalOpaqueNonceRemainsContained(t *testing.T) {
	// Synthetic base64url-compatible opaque resource/capability identifier;
	// not an action name, hex digest, UUID or a production identifier.
	const nonce = "kDvYqZrTnXmWsUaPcBhLgEoIfJsNvRyT"
	for _, input := range []string{
		"GET /api/v8/widgets/" + nonce,
		"GET /api/v8/widgets/" + nonce + "/",
	} {
		got, err := SanitizePortalTechnicalOutputText(input)
		if err == nil && strings.Contains(got, nonce) {
			t.Errorf("opaque resource identifier escaped containment: %q", got)
		}
	}
}
