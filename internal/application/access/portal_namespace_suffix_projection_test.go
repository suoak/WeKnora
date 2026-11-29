package access

import (
	"strings"
	"testing"
)

func TestPortalTechnicalNamespaceValueCannotPrefixOpaqueSuffix(t *testing.T) {
	// A regex match ending at '['/'{' must not turn a longer field value
	// containing an object/capability suffix into a namespace-only declaration.
	for _, value := range []string{
		"/api/v8{SYNTHETIC_OPAQUE}", "/api/v8[SYNTHETIC_OPAQUE]",
		"/v8{SYNTHETIC_OPAQUE}", "/v8[SYNTHETIC_OPAQUE]",
	} {
		got, err := SanitizePortalTechnicalOutputText("API Prefix: " + value)
		if err == nil && strings.Contains(got, value) {
			t.Errorf("namespace-only exception retained a longer value: %q", got)
		}
	}
}
