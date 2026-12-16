package types

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/assetlifecycle/wikiref"
	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

// This exercises the real SQLite predicate, not serving authority. The deadline
// is a failure boundary: interruption never substitutes for a correct result.
// Runtime and timing evidence comes only from executing this exact test.
func TestWikiProducerSQLiteUTF8MaximumSizeWorkload(t *testing.T) {
	require.Equal(t, 2*time.Second, wikiMetadataProofDuration)
	require.Equal(t, 2048, wikiref.ProducerSourcesMaxKeys)
	digest := strings.Repeat("a", wikiref.ProducerSourceVersionHexLen)
	versions := make(map[string]string, wikiref.ProducerSourcesMaxKeys)
	for i := 0; i < wikiref.ProducerSourcesMaxKeys; i++ {
		versions[fmt.Sprintf("k%04d", i)] = digest
	}
	encoded, err := json.Marshal(versions)
	require.NoError(t, err)
	canonical := string(encoded)
	require.Less(t, len(canonical), wikiref.ProducerSourcesMaxBytes-1)
	padding := strings.Repeat(" ", wikiref.ProducerSourcesMaxBytes-1-len(canonical))
	nearLimit := canonical + padding

	// Keep the malformed byte inside an otherwise valid JSON key, so rejection
	// cannot be explained by the digest grammar or invalid outer JSON syntax.
	invalidEarly := []byte(nearLimit)
	require.Equal(t, byte('k'), invalidEarly[2])
	invalidEarly[2] = 0x80
	invalidLate := []byte(padding + canonical)
	lastKey := strings.LastIndex(string(invalidLate), `"k2047"`)
	require.Positive(t, lastKey)
	invalidLate[lastKey+1] = 0x80
	unicodeVersions := make(map[string]string, wikiref.ProducerSourcesMaxKeys)
	for key, version := range versions {
		unicodeVersions[strings.Repeat("😀", 7)+key] = version
	}
	unicodeEncoded, err := json.Marshal(unicodeVersions)
	require.NoError(t, err)
	require.Less(t, len(unicodeEncoded), wikiref.ProducerSourcesMaxBytes)
	unicodeNearLimit := string(unicodeEncoded) + strings.Repeat(" ", wikiref.ProducerSourcesMaxBytes-1-len(unicodeEncoded))

	cases := []struct {
		name string
		raw  string
		want bool
		keys int
	}{
		{"small_valid_map", `{"doc":"` + digest + `"}`, true, 1},
		{"exact_2048_key_canonical_map", canonical, true, wikiref.ProducerSourcesMaxKeys},
		{"near_256KiB_bounded_whitespace", nearLimit, true, wikiref.ProducerSourcesMaxKeys},
		{"exact_256KiB_bounded_whitespace", nearLimit + " ", true, wikiref.ProducerSourcesMaxKeys},
		{"near_256KiB_invalid_early_byte", string(invalidEarly), false, 0},
		{"near_256KiB_invalid_late_byte", string(invalidLate), false, 0},
		{"valid_raw_supplementary_unicode", `{"😀":"` + digest + `"}`, true, 1},
		{"near_256KiB_2048_supplementary_unicode_keys", unicodeNearLimit, true, wikiref.ProducerSourcesMaxKeys},
	}
	predicate, err := wikiref.ProducerSourcesValidSQL("sqlite", "mp", true)
	require.NoError(t, err)
	query := "SELECT (" + predicate + ") FROM producer_utf8_candidates AS mp"

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.LessOrEqual(t, len(tc.raw), wikiref.ProducerSourcesMaxBytes)
			parsed, parseErr := wikiref.ParseProducerSources(tc.raw)
			require.Equal(t, tc.want, parseErr == nil, "Go parser must agree with the deterministic fixture")
			if tc.want {
				require.Len(t, parsed, tc.keys)
			} else {
				require.ErrorIs(t, parseErr, wikiref.ErrInvalidProducerSources)
			}

			// Each case owns one real SQLite connection/table. It has no policy,
			// issuer, provenance, selected-set, or metadata approval side effects.
			db, err := sql.Open("sqlite3", ":memory:")
			require.NoError(t, err)
			db.SetMaxOpenConns(1)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			_, err = db.Exec("CREATE TABLE producer_utf8_candidates(source_versions TEXT NOT NULL)")
			require.NoError(t, err)
			_, err = db.Exec("INSERT INTO producer_utf8_candidates(source_versions) VALUES(?)", tc.raw)
			require.NoError(t, err)

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			started := time.Now()
			valid, readErr := func() (valid bool, readErr error) {
				rows, err := db.QueryContext(ctx, query)
				if err != nil {
					return false, err
				}
				if rows == nil {
					return false, errors.New("SQLite workload returned nil rows")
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
					return false, errors.New("SQLite workload predicate returned NULL")
				}
				if rows.Next() {
					return false, errors.New("SQLite workload returned multiple rows")
				}
				return result.Bool, rows.Err()
			}()
			elapsed := time.Since(started)
			contextErr := ctx.Err()
			outcome := "completed"
			if contextErr != nil {
				outcome = "context_stopped_query_failed"
			} else if readErr != nil {
				outcome = "query_failed"
			}
			var sqlTruth any = valid
			if readErr != nil {
				sqlTruth = "unavailable"
			}
			t.Logf("candidate_bytes=%d go_valid=%t sql_valid=%v elapsed=%s deadline=2s safe_context_outcome=%s context_error=%v query_error=%v",
				len(tc.raw), parseErr == nil, sqlTruth, elapsed, outcome, contextErr, readErr)
			require.NoError(t, readErr, "query interruption or failure remains FAIL; optimize production separately")
			require.NoError(t, contextErr, "the full query must finish within its explicit proof deadline")
			require.LessOrEqual(t, elapsed, 2*time.Second, "deadline overrun remains FAIL")
			require.Equal(t, parseErr == nil, valid, "SQLite and Go must agree within the proof deadline")
		})
	}
}
