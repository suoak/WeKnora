package wikiref

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseProducerSourcesGrammar(t *testing.T) {
	hexA := strings.Repeat("a", 64)
	hexB := strings.Repeat("0", 32) + strings.Repeat("f", 32)
	maxASCIIKey := strings.Repeat("k", ProducerSourceIDMaxBytes)
	maxUTF8Key := strings.Repeat("汉", 12)  // 12 * 3 = 36 UTF-8 bytes
	overUTF8Key := strings.Repeat("汉", 13) // 13 * 3 = 39 UTF-8 bytes

	t.Run("valid", func(t *testing.T) {
		got, err := ParseProducerSources(`{"doc-a":"` + hexA + `","doc-b":"` + hexB + `"}`)
		require.NoError(t, err)
		require.Equal(t, map[string]string{"doc-a": hexA, "doc-b": hexB}, got)
		require.Equal(t, []string{"doc-a", "doc-b"}, SortedProducerSourceIDs(got))

		got, err = ParseProducerSources(`{"` + maxASCIIKey + `":"` + hexA + `","` + maxUTF8Key + `":"` + hexB + `"}`)
		require.NoError(t, err)
		require.Len(t, got, 2)

		// Literal escaped backslash followed by u0000 or uD800 is NOT a NUL or
		// surrogate escape; valid raw 4-byte UTF-8 emoji is accepted within 36 bytes.
		got, err = ParseProducerSources(`{"\\u0000":"` + hexA + `","\\ud800":"` + hexB + `","😀":"` + hexA + `"}`)
		require.NoError(t, err)
		require.Len(t, got, 3)

		// Syntactically valid manual key map is parsed by the low-level parser;
		// callers must authenticate manual seals via the exact manual protocol.
		got, err = ParseProducerSources(`{"` + ManualProofKey + `":"` + hexA + `"}`)
		require.NoError(t, err)
		require.Equal(t, hexA, got[ManualProofKey])
	})

	t.Run("exact_key_limit", func(t *testing.T) {
		build := func(n int) string {
			var b strings.Builder
			b.WriteByte('{')
			for i := 0; i < n; i++ {
				if i > 0 {
					b.WriteByte(',')
				}
				fmt.Fprintf(&b, `"k%04d":"%s"`, i, hexA)
			}
			b.WriteByte('}')
			return b.String()
		}
		got, err := ParseProducerSources(build(ProducerSourcesMaxKeys))
		require.NoError(t, err)
		require.Len(t, got, ProducerSourcesMaxKeys)

		_, err = ParseProducerSources(build(ProducerSourcesMaxKeys + 1))
		require.ErrorIs(t, err, ErrInvalidProducerSources)
	})

	t.Run("invalid", func(t *testing.T) {
		oversized := `{"a":"` + hexA + `"}` + strings.Repeat(" ", ProducerSourcesMaxBytes)
		cases := map[string]string{
			"empty":                   "",
			"empty_object":            "{}",
			"array":                   `["a"]`,
			"null":                    `null`,
			"string":                  `"abc"`,
			"number":                  `123`,
			"malformed":               `{"a":"` + hexA,
			"trailing_object":         `{"a":"` + hexA + `"}{}`,
			"trailing_scalar":         `{"a":"` + hexA + `"} 1`,
			"duplicate_literal":       `{"a":"` + hexA + `","a":"` + hexB + `"}`,
			"duplicate_escaped":       `{"\u0061":"` + hexA + `","a":"` + hexB + `"}`,
			"empty_key":               `{"":"` + hexA + `"}`,
			"ascii_key_37":            `{"` + maxASCIIKey + `x":"` + hexA + `"}`,
			"utf8_key_39_bytes":       `{"` + overUTF8Key + `":"` + hexA + `"}`,
			"invalid_utf8":            string([]byte{'{', '"', 0xff, '"', ':', '"'}) + hexA + `"}`,
			"raw_nul_byte":            "{\"a\x00b\":\"" + hexA + `"}`,
			"escaped_nul_lower":       `{"a\u0000b":"` + hexA + `"}`,
			"escaped_nul_after_bs":    `{"a\\\u0000b":"` + hexA + `"}`,
			"lone_high_surrogate":     `{"\uD800":"` + hexA + `"}`,
			"lone_low_surrogate":      `{"\uDC00":"` + hexA + `"}`,
			"lone_high_lower":         `{"\ud83d":"` + hexA + `"}`,
			"paired_surrogate_escape": `{"\uD83D\uDE00":"` + hexA + `"}`,
			"uppercase_hex":           `{"a":"` + strings.Repeat("A", 64) + `"}`,
			"short_hex":               `{"a":"` + strings.Repeat("a", 63) + `"}`,
			"long_hex":                `{"a":"` + strings.Repeat("a", 65) + `"}`,
			"non_hex":                 `{"a":"` + strings.Repeat("g", 64) + `"}`,
			"null_value":              `{"a":null}`,
			"number_value":            `{"a":123}`,
			"bool_value":              `{"a":true}`,
			"array_value":             `{"a":["` + hexA + `"]}`,
			"object_value":            `{"a":{"nested":"` + hexA + `"}}`,
			"oversized_whitespace":    oversized,
		}
		for name, raw := range cases {
			t.Run(name, func(t *testing.T) {
				_, err := ParseProducerSources(raw)
				require.ErrorIs(t, err, ErrInvalidProducerSources)
			})
		}
	})
}

func TestProducerSourcesSQLBuilderTemplatesAndSafety(t *testing.T) {
	pgSoft, err := ProducerSourcesValidSQL("postgres", "mp", true)
	require.NoError(t, err)
	require.Contains(t, pgSoft, "pg_catalog.pg_input_is_valid")
	require.Contains(t, pgSoft, "json_each")
	require.Contains(t, pgSoft, "jsonb_object_keys")
	require.Contains(t, pgSoft, "octet_length")

	// Older PostgreSQL without pg_input_is_valid MUST NOT emit unavailable
	// function references or raw JSON casts at parse time.
	pgLegacy, err := ProducerSourcesValidSQL("postgres", "mp", false)
	require.NoError(t, err)
	require.Equal(t, "false", pgLegacy)
	require.NotContains(t, pgLegacy, "pg_input_is_valid")
	require.NotContains(t, pgLegacy, "::json")

	pgLegacyContains, err := ProducerSourcesContainsKeySQL("postgres", "mp", false)
	require.NoError(t, err)
	require.Equal(t, "false", pgLegacyContains)
	require.NotContains(t, pgLegacyContains, "pg_input_is_valid")
	require.NotContains(t, pgLegacyContains, "jsonb_exists")

	_, err = ProducerSourcesSafeObjectSQL("postgres", "mp", false)
	require.Error(t, err)

	sqliteSoft, err := ProducerSourcesValidSQL("sqlite", "mp", true)
	require.NoError(t, err)
	require.Contains(t, sqliteSoft, "json_valid")
	require.Contains(t, sqliteSoft, "count(DISTINCT")
	require.Contains(t, sqliteSoft, "CAST(")

	sqliteLegacy, err := ProducerSourcesValidSQL("sqlite", "mp", false)
	require.NoError(t, err)
	require.Equal(t, "0", sqliteLegacy)
	require.NotContains(t, sqliteLegacy, "json_valid")
	require.NotContains(t, sqliteLegacy, "json_each")

	for _, bad := range []string{"", "a.b", "mp;DROP TABLE wiki_pages", `"mp`, "mp JOIN x"} {
		_, err = ProducerSourcesValidSQL("postgres", bad, true)
		require.Error(t, err)
		_, err = ProducerSourcesContainsKeySQL("sqlite", bad, true)
		require.Error(t, err)
	}
	_, _, err = ProducerSourcesEachKeySQL("postgres", "mp", "bad alias", true)
	require.Error(t, err)
	_, err = ProducerSourcesValidSQL("mysql", "mp", true)
	require.Error(t, err)
}
