package wikiref

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

func TestProducerSourcesSQLiteDecodedKeyUTF8Differential(t *testing.T) {
	digest := strings.Repeat("a", ProducerSourceVersionHexLen)
	object := func(key, value string) string { return `{"` + key + `":"` + value + `"}` }
	valid := object("doc", digest)
	type vector struct {
		name string
		raw  string
		want bool
	}
	cases := []vector{
		{"valid", valid, true},
		{"raw_nul_top_level", "\x00", false},
		{"raw_nul_before_object", "\x00" + valid, false},
		{"raw_nul_trailing", valid + "\x00", false},
		{"raw_nul_trailing_whitespace", valid + " \x00\t", false},
		{"raw_nul_key", object("do\x00c", digest), false},
		{"raw_nul_value_early", object("doc", "\x00"+digest[1:]), false},
		{"raw_nul_value_late", object("doc", digest[:63]+"\x00"), false},
		{"raw_nul_structural", `{"doc"` + "\x00" + `:"` + digest + `"}`, false},
		{"escaped_nul_value", object("doc", digest[:63]+`\u0000`), false},
		{"escaped_high_surrogate_value", object("doc", digest[:61]+`\ud800`), false},
		{"escaped_low_surrogate_value", object("doc", digest[:61]+`\udfff`), false},
		{"escaped_paired_surrogate_value", object("doc", digest[:60]+`\ud83d\ude00`), false},
		{"escaped_bmp_key", object(`\u6c49`, digest), true},
		{"escaped_bmp_boundary", object(`\ud7ff\ue000`, digest), true},
		{"escaped_hex_value", object("doc", strings.Repeat(`\u0061`, 64)), true},
		{"decoded_duplicate_ascii", `{"doc":"` + digest + `","\u0064oc":"` + digest + `"}`, false},
		{"decoded_duplicate_bmp", `{"汉":"` + digest + `","\u6c49":"` + digest + `"}`, false},
		{"distinct_case_keys", `{"A":"` + digest + `","a":"` + digest + `"}`, true},
		{"raw_supplementary_key", object("😀", digest), true},
		{"supplementary_36_byte_key", object(strings.Repeat("😀", 9), digest), true},
		{"supplementary_40_byte_key", object(strings.Repeat("😀", 10), digest), false},
		{"bmp_36_byte_key", object(strings.Repeat("汉", 12), digest), true},
		{"bmp_39_byte_key", object(strings.Repeat("汉", 13), digest), false},
		{"nonhex_multibyte_64_byte_value", object("doc", strings.Repeat("é", 32)), false},
		{"nonhex_supplementary_64_byte_value", object("doc", strings.Repeat("😀", 16)), false},
		{"64_character_65_byte_value", object("doc", digest[:63]+"é"), false},
		{"uppercase_value", object("doc", strings.Repeat("A", 64)), false},
		{"nontext_value", `{"doc":64}`, false},
		{"empty_key", object("", digest), false},
		{"malformed_object", `{"unterminated`, false},
		{"nonobject_array", `[]`, false},
		{"trailing_invalid_byte", valid + "\x80", false},
		{"leading_invalid_byte", "\x80" + valid, false},
	}
	for _, raw := range []string{"\u0080", "\u07ff", "\u0800", "\ud7ff", "\ue000", "\uffff", "\U00010000", "\U0010ffff"} {
		cases = append(cases, vector{fmt.Sprintf("valid_rfc3629_boundary_%x", raw), object(raw, digest), true})
	}
	// Even backslash runs represent literal backslash-u text. Odd runs contain
	// a real forbidden wire escape, including valid paired UTF-16 surrogates.
	for slashes := 1; slashes <= 6; slashes++ {
		for _, escape := range []string{"u0000", "uD800", "udfff", "uD83D"} {
			key := strings.Repeat(`\`, slashes) + escape
			if escape == "uD83D" {
				key += strings.Repeat(`\`, slashes) + "uDE00"
			}
			cases = append(cases, vector{fmt.Sprintf("wire_%s_backslashes_%d", escape, slashes), object(key, digest), slashes%2 == 0})
		}
	}
	invalidSequences := []struct {
		name string
		raw  string
	}{
		{"lone_continuation_low", "\x80"}, {"lone_continuation_high", "\xbf"},
		{"forbidden_lead_c0", "\xc0"}, {"forbidden_lead_c1", "\xc1"},
		{"overlong_two", "\xc0\xaf"}, {"truncated_two", "\xc2"}, {"bad_continuation_two", "\xc2A"},
		{"overlong_three", "\xe0\x80\xaf"}, {"truncated_three", "\xe2\x82"}, {"bad_continuation_three", "\xe2(\xa1"},
		{"surrogate_low", "\xed\xa0\x80"}, {"surrogate_high", "\xed\xbf\xbf"},
		{"overlong_four", "\xf0\x80\x80\xaf"}, {"truncated_four", "\xf0\x9f\x98"},
		{"bad_continuation_four", "\xf0\x9fA\x80"}, {"above_unicode_max", "\xf4\x90\x80\x80"},
		{"forbidden_lead_f5", "\xf5\x80\x80\x80"}, {"forbidden_lead_ff", "\xff"},
	}
	for _, sequence := range invalidSequences {
		for _, late := range []bool{false, true} {
			key, value := sequence.raw+strings.Repeat("k", ProducerSourceIDMaxBytes-len(sequence.raw)), sequence.raw+digest[len(sequence.raw):]
			if late {
				key = strings.Repeat("k", ProducerSourceIDMaxBytes-len(sequence.raw)) + sequence.raw
				value = digest[:ProducerSourceVersionHexLen-len(sequence.raw)] + sequence.raw
			}
			cases = append(cases,
				vector{fmt.Sprintf("invalid_key_%s_late_%t", sequence.name, late), object(key, digest), false},
				vector{fmt.Sprintf("invalid_value_%s_late_%t", sequence.name, late), object("doc", value), false})
		}
	}
	versions := make(map[string]string, ProducerSourcesMaxKeys)
	for i := 0; i < ProducerSourcesMaxKeys; i++ {
		versions[fmt.Sprintf("k%04d", i)] = digest
	}
	canonical, err := json.Marshal(versions)
	require.NoError(t, err)
	padToLimit := func(raw string) string {
		require.LessOrEqual(t, len(raw), ProducerSourcesMaxBytes)
		return raw + strings.Repeat(" ", ProducerSourcesMaxBytes-len(raw))
	}
	delete(versions, fmt.Sprintf("k%04d", ProducerSourcesMaxKeys-1))
	duplicateBase, err := json.Marshal(versions)
	require.NoError(t, err)
	maxDuplicate := string(duplicateBase[:len(duplicateBase)-1]) + `,"\u006b0000":"` + digest + `"}`
	cases = append(cases, vector{"maximum_2048_keys", string(canonical), true},
		vector{"maximum_256KiB_whitespace", padToLimit(string(canonical)), true},
		vector{"maximum_whitespace_small_map", padToLimit(valid), true},
		vector{"oversized_wire", padToLimit(valid) + " ", false},
		vector{"maximum_whitespace_decoded_duplicate", padToLimit(maxDuplicate), false},
		vector{"huge_key_bounded_before_walk", object(strings.Repeat("k", ProducerSourcesMaxBytes-100), digest), false})
	versions[fmt.Sprintf("k%04d", ProducerSourcesMaxKeys-1)] = digest
	versions["extra"] = digest
	tooMany, err := json.Marshal(versions)
	require.NoError(t, err)
	cases = append(cases, vector{"over_2048_keys", string(tooMany), false})

	db, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.Exec("CREATE TABLE producer_utf8_input(source_versions TEXT NOT NULL)")
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO producer_utf8_input(source_versions) VALUES('')")
	require.NoError(t, err)
	predicate, err := ProducerSourcesValidSQL("sqlite", "mp", true)
	require.NoError(t, err)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, parseErr := ParseProducerSources(tc.raw)
			require.Equal(t, tc.want, parseErr == nil, "Go parser fixture truth")
			if !tc.want {
				require.ErrorIs(t, parseErr, ErrInvalidProducerSources)
			}
			_, err := db.Exec("UPDATE producer_utf8_input SET source_versions=?", tc.raw)
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			started := time.Now()
			valid, readErr := scanProducerSQLiteUTF8Test(ctx, db, "SELECT ("+predicate+") FROM producer_utf8_input AS mp")
			elapsed := time.Since(started)
			contextErr := ctx.Err()
			var sqlTruth any = valid
			if readErr != nil {
				sqlTruth = "unavailable"
			}
			t.Logf("candidate_bytes=%d go_valid=%t sql_valid=%v elapsed=%s deadline=2s context_error=%v query_error=%v",
				len(tc.raw), parseErr == nil, sqlTruth, elapsed, contextErr, readErr)
			require.NoError(t, readErr, "SQL failure or timeout remains FAIL")
			require.NoError(t, contextErr)
			require.LessOrEqual(t, elapsed, 2*time.Second)
			require.Equal(t, parseErr == nil, valid)
		})
	}
}

func scanProducerSQLiteUTF8Test(ctx context.Context, db *sql.DB, query string) (valid bool, readErr error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return false, err
	}
	if rows == nil {
		return false, errors.New("SQLite differential returned nil rows")
	}
	defer func() { readErr = errors.Join(readErr, rows.Close()) }()
	if !rows.Next() {
		return false, errors.Join(sql.ErrNoRows, rows.Err())
	}
	var result sql.NullBool
	if err := rows.Scan(&result); err != nil {
		return false, err
	}
	if !result.Valid {
		return false, errors.New("SQLite differential predicate returned NULL")
	}
	if rows.Next() {
		return false, errors.New("SQLite differential returned multiple rows")
	}
	return result.Bool, rows.Err()
}

func TestProducerSourcesSQLiteRawNULSafeObject(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	safeObject, err := ProducerSourcesSafeObjectSQL("sqlite", "mp", true)
	require.NoError(t, err)
	digest := strings.Repeat("a", ProducerSourceVersionHexLen)
	for _, tc := range []struct{ name, raw string }{
		{"top_level", "\x00"},
		{"trailing", `{"doc":"` + digest + `"}` + "\x00"},
		{"key", `{"do` + "\x00" + `c":"` + digest + `"}`},
		{"value", `{"doc":"` + digest[:63] + "\x00" + `"}`},
		{"structural", `{"doc"` + "\x00" + `:"` + digest + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, parseErr := ParseProducerSources(tc.raw)
			require.ErrorIs(t, parseErr, ErrInvalidProducerSources)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			var object string
			err := db.QueryRowContext(ctx, "SELECT ("+safeObject+") FROM (SELECT CAST(? AS TEXT) AS source_versions) mp", tc.raw).Scan(&object)
			require.NoError(t, err)
			require.NoError(t, ctx.Err())
			require.Equal(t, "{}", object, "raw NUL must never reach the JSON key iterator")
		})
	}
}
