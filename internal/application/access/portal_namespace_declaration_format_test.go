package access

import (
	"strings"
	"testing"
)

func TestPortalTechnicalNamespaceRejectsEncodedAndInvisibleFieldValues(t *testing.T) {
	for _, value := range []string{
		"/api/v8%7bSYNTHETIC_OPAQUE%7d", "/api/v8%5bSYNTHETIC_OPAQUE%5d",
		"/api/v8\u200b", "/api/v%38", "/api/v8&#10;",
	} {
		got, err := SanitizePortalTechnicalOutputText("API Prefix: " + value)
		if err == nil && strings.Contains(got, "/api/v8") {
			t.Errorf("nonliteral namespace established exception: %q", value)
		}
	}
}

func TestPortalTechnicalNamespaceRejectsManufacturedOrMultilineFields(t *testing.T) {
	for _, text := range []string{
		"API%20Prefix: /api/v8", "API Prefix%3A /api/v8", "API Prefix:\n/api/v8",
	} {
		got, err := SanitizePortalTechnicalOutputText(text)
		if err == nil && strings.Contains(got, "/api/v8") {
			t.Error("manufactured/multiline declaration established exception")
		}
	}
}
