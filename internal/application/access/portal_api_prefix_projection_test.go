package access

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPortalTechnicalDeclaredVersionNamespace(t *testing.T) {
	for _, input := range []string{
		"API Prefix: `/api/v8`",
		"API 前缀： /api/v8/",
		"接口前缀： /v8",
	} {
		t.Run(input, func(t *testing.T) {
			got, err := SanitizePortalTechnicalOutputText(input)
			require.NoError(t, err)
			require.Equal(t, input, got)
			again, err := SanitizePortalTechnicalOutputText(got)
			require.NoError(t, err)
			require.Equal(t, got, again)
			ordinary, err := SanitizePortalOutputText(input)
			require.NoError(t, err)
			require.NotEqual(t, input, ordinary, "ordinary output containment remains unchanged")
		})
	}
	query := "POST /api/v8/widgets/activate/"
	require.Error(t, ValidatePortalQuery(query), "output opt-in must not change query policy")
	strict, err := SanitizePortalText(query)
	require.NoError(t, err)
	require.NotEqual(t, query, strict)
}

func TestPortalTechnicalNamespaceDoesNotEnableFullResourcePaths(t *testing.T) {
	for _, path := range []string{
		"/api/v8/widgets/aBcDeFgHiJkLmNoPqRsTuVwXyZaBcDeF",
		"/api/v8/widgets/aBcDeFgHiJkLmNoPqRsTuVwXyZaBcDeF/",
		"/api/v8/widgets/activate/", "/api/v8/widgets/activate", "/v8/widgets/activate",
	} {
		got, err := SanitizePortalTechnicalOutputText("GET `" + path + "` remaining text")
		require.NoError(t, err)
		require.NotContains(t, got, path)
		require.Contains(t, got, "remaining text")
	}
	for _, value := range []string{
		"/api/v8{SYNTHETIC_OPAQUE}", "/api/v8[SYNTHETIC_OPAQUE]",
		"/v8{SYNTHETIC_OPAQUE}", "/v8[SYNTHETIC_OPAQUE]",
		"/api/v8%7bSYNTHETIC_OPAQUE%7d", "/api/v8\u200b",
	} {
		got, err := SanitizePortalTechnicalOutputText("API Prefix: " + value)
		require.NoError(t, err)
		require.NotContains(t, got, "/api/v8")
		if len(value) > 2 && value[:2] == "/v" {
			require.NotContains(t, got, "/v8")
		}
	}
}

func TestPortalTechnicalAPIPrefixedRoutesKeepContainment(t *testing.T) {
	for _, input := range []string{
		"API Prefix: /api/v8?token=SYNTHETIC_SECRET",
		"API Prefix: /v8#SYNTHETIC_SECRET",
		"API Prefix: /v8?signature=SYNTHETIC_SECRET",
		"POST /api/v8/widgets/read?token=SYNTHETIC_SECRET",
		"POST /api/v8/files/private/",
		"POST /api/v8/widgets/abcd-efgh-ijkl-mnop/",
		"POST /api/v8/widgets/aabbccddeeff00112233445566778899/",
		"POST %2Fapi%2Fv8%2Fwidgets%2Factivate%2F",
		"POST /api%2fv8/widgets/activate/",
		"POST /api/v8/widgets/%252e%252e/private/",
		"POST /api/v8/wid\u200bgets/activate/",
		"POST /api/v8/widgets/../private/",
		"POST /api/v0/widgets/activate/",
		"API Prefix: https://storage.invalid/api/v8",
		"API Prefix: /home/private",
		"API Prefix: /widgets",
		"ordinary /api/v8/widgets/activate/ text",
		"URL: /api/v8",
	} {
		t.Run(input, func(t *testing.T) {
			got, err := SanitizePortalTechnicalOutputText(input + " remaining text")
			require.NoError(t, err)
			require.NotContains(t, got, input)
			require.NotContains(t, got, "SYNTHETIC_SECRET")
			require.NotContains(t, got, "storage.invalid")
			require.Contains(t, got, "remaining text")
		})
	}
	input := "POST `/v8/widgets/activate/` and POST `/api/v8/files/private/?token=SYNTHETIC_SECRET`"
	got, err := SanitizePortalTechnicalOutputText(input)
	require.NoError(t, err)
	require.Contains(t, got, "/v8/widgets/activate/")
	require.NotContains(t, got, "/api/v8/files/")
	require.NotContains(t, got, "SYNTHETIC_SECRET")
}
