package repository

// Private conceptual measurement only. No production search/source relation is
// exercised: tenant/caller authorization, publication/retained snapshots,
// lifecycle holds, source seals/receipts/epochs, endpoint authorization queries,
// navigation validation, final revocation checks and response/cursor assembly
// are ALL OMITTED. The synthetic anchor is a fixture assertion, not authority.
// U1 here is a strict ASCII, one-token subset, not the proposed Unicode grammar.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const wikiProbeQueryTimeout = 60 * time.Second  // operational cancellation, not a latency acceptance threshold
const wikiProbeFixtureTimeout = 3 * time.Minute // COPY/CREATE INDEX only; never measured queries

type wikiProbeProfile struct {
	name                    string
	n, uncertain            int
	canonical, compressible bool
	density                 string
}

// TestWikiSearchPartitionPostgresProbe is root-run only, under the native
// runner's unchanged resource guard. No t.Parallel: one dataset/index at a time.
func TestWikiSearchPartitionPostgresProbe(t *testing.T) {
	if os.Getenv("WIKI_SEARCH_PARTITION_PROBE") != "true" {
		t.Skip("private measurement requires WIKI_SEARCH_PARTITION_PROBE=true")
	}
	batch := os.Getenv("WIKI_SEARCH_PARTITION_BATCH")
	if batch == "" {
		batch = "all"
	}
	switch batch {
	case "all", "upper-and-density":
	default:
		t.Fatal("unknown WIKI_SEARCH_PARTITION_BATCH; allowed values: all, upper-and-density")
	}
	profiles := []wikiProbeProfile{{name: "compressible_control_20000", n: 20000, compressible: true}}
	for _, n := range []int{20000, 40000, 100000} {
		for _, canonical := range []bool{false, true} {
			for _, r := range []int{0, 1, 50, 500} {
				profiles = append(profiles, wikiProbeProfile{name: fmt.Sprintf("entropy_%d_canonical_%t_r_%d", n, canonical, r), n: n, uncertain: r, canonical: canonical})
			}
		}
	}
	profiles = append(profiles,
		wikiProbeProfile{name: "entropy_20000_external_markdown_sparse_500", n: 20000, uncertain: 500, density: "markdown"},
		wikiProbeProfile{name: "entropy_20000_gfm_sparse_500", n: 20000, uncertain: 500, density: "gfm"},
		wikiProbeProfile{name: "entropy_20000_r_4097", n: 20000, uncertain: 4097},
		wikiProbeProfile{name: "entropy_20000_r_3000_byte_cliff", n: 20000, uncertain: 3000},
		wikiProbeProfile{name: "entropy_20000_external_markdown_25pct", n: 20000, uncertain: 5000, density: "markdown"},
		wikiProbeProfile{name: "entropy_20000_gfm_100pct", n: 20000, uncertain: 20000, density: "gfm"})
	expectedCount := 31
	if batch == "upper-and-density" {
		selected := make([]wikiProbeProfile, 0, 6)
		for _, profile := range profiles {
			switch profile.name {
			case "compressible_control_20000", "entropy_100000_canonical_false_r_0",
				"entropy_20000_r_4097", "entropy_20000_r_3000_byte_cliff",
				"entropy_20000_external_markdown_25pct", "entropy_20000_gfm_100pct":
				selected = append(selected, profile)
			}
		}
		profiles, expectedCount = selected, 6
	}
	if len(profiles) != expectedCount {
		t.Fatal("closed batch profile count mismatch")
	}
	names := make([]string, len(profiles))
	for i, profile := range profiles {
		names[i] = profile.name
	}
	// Selection validation and receipt precede every database operation.
	wikiProbeLog(t, map[string]any{"event": "batch_selection", "batch": batch, "profile_names": names, "profile_count": len(names), "full_matrix_selected": batch == "all", "runtime_acceptance": false})
	conn, table := wikiProbePostgres(t)
	wikiProbeLog(t, map[string]any{"event": "scope", "baseline": "68ad0417c34f534d553e9f48009ad80c1d7db382", "fixture_only": true,
		"cache": "uncontrolled warm cache; no flushing; native control precedes classifier", "runtime_acceptance": false,
		"omitted": "authorization,publication,snapshots,lifecycle,source,seals,receipts,epochs,endpoint-proof,navigation,final-recheck,cursors",
		"u1":      "only exact [[anchor|visible]]; synthetic same-KB anchor; not full grammar", "personal_mcp": "not modeled; canonical rendering and downstream sanitizer can change text, including zero-[[ rows",
		"fixture_copy_index_client_seconds": 180, "fixture_copy_index_server_statement_seconds": 180, "measured_client_query_seconds": 60, "measured_server_statement_seconds": 60, "server_lock_seconds": 5})
	for _, profile := range profiles {
		t.Run(profile.name, func(t *testing.T) { wikiProbeDataset(t, conn, table, profile) })
		if t.Failed() {
			break
		} // setup/operator/timeout failures remain failures
	}
}

// Same explicit DSN contract as internal/testutil/syncdb.Open. Unlike that
// helper, no unrelated migrations or public extension lookup are needed. Only
// the native runner's disposable DB names are accepted; no application fallback.
func wikiProbePostgres(t *testing.T) (*pgx.Conn, string) {
	t.Helper()
	dsn := os.Getenv("SYNC_EXECUTION_POSTGRES_DSN")
	if dsn == "" {
		t.Fatal("enabled probe requires SYNC_EXECUTION_POSTGRES_DSN")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid private probe DSN")
	}
	if cfg.Database != "asset_journal_test" && cfg.Database != "weknora_evaluation_dataset_test" {
		t.Fatal("refuse database outside native runner disposable DB contract")
	}
	cfg.ConnectTimeout = 10 * time.Second
	cfg.RuntimeParams["statement_timeout"] = "60000"
	cfg.RuntimeParams["lock_timeout"] = "5000"
	cfg.RuntimeParams["search_path"] = "pg_catalog"
	cfg.DefaultQueryExecMode = pgx.QueryExecModeExec // no stale prepared plans across dataset recreation
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	conn, err := pgx.ConnectConfig(ctx, cfg)
	cancel()
	wikiProbeCheck(t, err, "connect")
	schema := "wiki_search_probe_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	name := pgx.Identifier{schema}.Sanitize()
	// Register independent bounded cleanup before schema creation/any fixture write.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cleanup, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			t.Error("probe namespace cleanup connection failed")
			return
		}
		defer cleanup.Close(ctx)
		if _, err = cleanup.Exec(ctx, "DROP SCHEMA IF EXISTS "+name+" CASCADE"); err != nil {
			t.Error("probe namespace cleanup failed")
		}
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = conn.Close(ctx)
	})
	wikiProbeExec(t, conn, "CREATE SCHEMA "+name)
	return conn, pgx.Identifier{schema, "pages"}.Sanitize()
}

// Fixed synthetic generation, bounded memory (one 6KiB row at a time). A local
// xorshift stream creates reproducible varied ASCII, with 96-byte words. This
// is a TOAST stress population, not representative prose or a latency claim.
type wikiProbeCopy struct {
	profile wikiProbeProfile
	i       int
	row     []any
}

func (s *wikiProbeCopy) Next() bool {
	s.i++
	if s.i > s.profile.n {
		return false
	}
	id := s.i
	var body string
	if s.profile.compressible {
		body = strings.Repeat("synthetic repeated control ", 240)
	} else {
		const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
		b := make([]byte, 6144)
		x := uint64(id)*0x9e3779b97f4a7c15 + 0x123456789abcdef
		for i := range b {
			x ^= x << 13
			x ^= x >> 7
			x ^= x << 17
			b[i] = alphabet[x%uint64(len(alphabet))]
			if i%97 == 96 {
				b[i] = ' '
			}
		}
		body = string(b)
	}
	if s.profile.canonical {
		body += " [[anchor|visible]]"
	}
	if id%997 == 0 {
		body += " probehit"
	}
	if id <= s.profile.uncertain {
		switch s.profile.density {
		case "markdown":
			body += " [docs](https://example.invalid/docs)"
		case "gfm":
			body += " https://example.invalid/docs www.example.invalid"
		default:
			body += " foo[[denied|hiddenneedle]]bar"
		}
	}
	var aliases any
	switch id % 4 {
	case 0:
		aliases = nil
	case 1:
		aliases = "null"
	case 2:
		aliases = `["aliasXmarker"]`
	default:
		aliases = `["safe"]`
	}
	s.row = []any{id, fmt.Sprintf("synthetic %d", id), fmt.Sprintf("p-%06d", id), "summarytail", body, aliases}
	return true
}
func (s *wikiProbeCopy) Values() ([]any, error) { return s.row, nil }
func (s *wikiProbeCopy) Err() error             { return nil }

// Classify ALL measured fields. The fixture has at most one alias, either SQL
// NULL, JSON null, or a single-element array. No regexp/locale slug inference.
func wikiProbeClass(table string) string {
	text := `(p.title||chr(10)||p.summary||chr(10)||p.content||chr(10)||coalesce(p.aliases->>0,''))`
	clean := `replace(` + text + `, '[[anchor|visible]]','')`
	return `(strpos(` + clean + `,'[')=0 AND strpos(` + clean + `,']')=0 AND strpos(` + clean + `,'<')=0 AND strpos(` + clean + `,chr(92))=0 AND ` + clean + ` !~* '(https?://|ftp://)' AND strpos(` + clean + `,'www.')=0 AND EXISTS(SELECT 1 FROM ` + table + ` e WHERE e.id=1 AND e.slug='anchor'))`
}

func wikiProbeDataset(t *testing.T, conn *pgx.Conn, table string, p wikiProbeProfile) {
	t.Helper()
	wikiProbeExec(t, conn, "CREATE TABLE "+table+`(id integer PRIMARY KEY,title text NOT NULL,slug text NOT NULL,summary text NOT NULL,content text NOT NULL,aliases jsonb)`)
	// Drop each population before the next, including on cancellation/failure.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, err := conn.Exec(ctx, "DROP TABLE IF EXISTS "+table); err != nil {
			t.Error("dataset drop failed; namespace cleanup remains registered")
		}
	})
	// Table is a quoted schema/table pair generated above, never a caller identifier.
	parts := strings.Split(strings.ReplaceAll(table, `"`, ""), ".")
	var n int64
	wikiProbeFixtureSetup(t, conn, "stream fixed synthetic rows", func(ctx context.Context, tx pgx.Tx) error {
		var err error
		n, err = tx.CopyFrom(ctx, pgx.Identifier{parts[0], parts[1]}, []string{"id", "title", "slug", "summary", "content", "aliases"}, &wikiProbeCopy{profile: p})
		return err
	})
	if n != int64(p.n) {
		t.Fatal("synthetic population count mismatch")
	}
	wikiProbeExec(t, conn, "UPDATE "+table+" SET slug='anchor' WHERE id=1")
	wikiProbeFixtureSetup(t, conn, "create fixture GIN index", func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "CREATE INDEX ON "+table+" USING gin(to_tsvector('simple',coalesce(title,'')||' '||coalesce(content,'')))")
		return err
	})
	wikiProbeExec(t, conn, "ANALYZE "+table)
	ctx, cancel := context.WithTimeout(context.Background(), wikiProbeQueryTimeout)
	var footprint struct {
		AvgRaw, AvgStored           float64
		Heap, Indexes, Toast, Total int64
	}
	err := conn.QueryRow(ctx, `SELECT avg(octet_length(content)),avg(pg_column_size(content)),pg_relation_size($1::regclass),pg_indexes_size($1::regclass),
	 coalesce((SELECT pg_total_relation_size(reltoastrelid) FROM pg_class WHERE oid=$1::regclass AND reltoastrelid<>0),0),pg_total_relation_size($1::regclass) FROM `+table, table).
		Scan(&footprint.AvgRaw, &footprint.AvgStored, &footprint.Heap, &footprint.Indexes, &footprint.Toast, &footprint.Total)
	cancel()
	wikiProbeCheck(t, err, "footprint")
	wikiProbeLog(t, map[string]any{"event": "population", "profile": p.name, "rows": n, "expected_r": p.uncertain, "compressible_control": p.compressible, "footprint": footprint})
	if footprint.Total > 12<<30 {
		t.Fatal("fixture exceeded planned 12GiB transient envelope")
	}
	ctx, cancel = context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	wikiProbeCheck(t, err, "repeatable read")
	counted := &wikiProbeCountingTx{Tx: tx}
	tx = counted
	requestStart := time.Now()
	defer func() {
		wikiProbeLog(t, map[string]any{"event": "measurement_request", "statements": counted.statements, "elapsed_ms": float64(time.Since(requestStart).Microseconds()) / 1000, "failed": t.Failed(), "includes_explain_and_statistics_instrumentation": true, "production_request_count": false})
	}()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(ctx)
	}()
	class := wikiProbeClass(table)
	// Native GIN control has exactly the same fixed FTS query as partition FTS.
	wikiProbeExplain(t, ctx, tx, table, "native_gin_control", `SELECT id FROM `+table+` p WHERE to_tsvector('simple',coalesce(title,'')||' '||coalesce(content,'')) @@ plainto_tsquery('simple',$1)`, "probehit")
	var u, r, u0 int64
	wikiProbeScan(t, ctx, tx, `SELECT count(*) FILTER(WHERE `+class+`), count(*) FILTER(WHERE NOT `+class+`),count(*) FILTER(WHERE `+class+` AND strpos(content,'[[')=0) FROM `+table+` p`, nil, &u, &r, &u0)
	if u+r != int64(p.n) || r != int64(p.uncertain) {
		t.Fatal("disjoint U/R fixture cardinality mismatch")
	}
	wikiProbeExplain(t, ctx, tx, table, "complete_uncertain_enumeration", `SELECT id,octet_length(title)+octet_length(slug)+octet_length(summary)+octet_length(content)+coalesce(octet_length(aliases::text),0) AS raw_bytes FROM `+table+` p WHERE NOT `+class+` ORDER BY id`)
	start := time.Now()
	qctx, qcancel := context.WithTimeout(ctx, wikiProbeQueryTimeout)
	rows, err := tx.Query(qctx, `SELECT id,octet_length(title)+octet_length(slug)+octet_length(summary)+octet_length(content)+coalesce(octet_length(aliases::text),0) FROM `+table+` p WHERE NOT `+class+` ORDER BY id`)
	wikiProbeCheck(t, err, "complete R headers")
	defer qcancel()
	defer rows.Close()
	var ids []int32
	var rawBytes, count int64
	for rows.Next() {
		var id int32
		var size int64
		wikiProbeCheck(t, rows.Scan(&id, &size), "R header scan")
		count++
		rawBytes += size
		if count <= 4096 {
			ids = append(ids, id)
		}
	}
	err = rows.Err()
	rows.Close()
	qcancel()
	wikiProbeCheck(t, err, "R header enumeration")
	if count != r {
		t.Fatal("R enumeration count mismatch")
	}
	admitted := count <= 4096 && rawBytes <= 16<<20
	wikiProbeLog(t, map[string]any{"event": "partition", "u": u, "u0": u0, "u1_only": u - u0, "r": r, "enumerated": count, "raw_bytes": rawBytes, "synthetic_projected_content_lower_bound_bytes": count * 6144, "header_elapsed_ms": float64(time.Since(start).Microseconds()) / 1000, "row_budget_exceeded": count > 4096, "byte_budget_exceeded": rawBytes > 16<<20, "row_byte_gate_admitted": admitted, "raw_query_prefilter": false, "all_application_budgets_implemented": false})
	// Expected IDs below are derived independently from synthetic generation,
	// not a full-corpus production oracle. R is projected with the real helper;
	// SQL evaluates all operators, with no Go regex/FTS/lower approximation.
	if !admitted {
		return
	} // measured refusal, explicitly no matching/partial result
	projectionStart := time.Now()
	projected := wikiProbeHydrate(t, ctx, tx, table, ids)
	payload, err := json.Marshal(projected)
	wikiProbeCheck(t, err, "encode private projected rows")
	if len(payload) > 32<<20 {
		t.Fatal("projected payload exceeded encoded budget")
	}
	wikiProbeLog(t, map[string]any{"event": "projection", "rows": len(projected), "encoded_bytes": len(payload), "elapsed_ms": float64(time.Since(projectionStart).Microseconds()) / 1000, "body_batches": (len(ids) + 63) / 64, "proof_endpoint_queries": 0, "proof_omitted": true})
	wikiProbeOperators(t, ctx, tx, table, class, string(payload), p)
}

type wikiProbeProjected struct {
	ID            int32   `json:"id"`
	Title         string  `json:"title"`
	Slug          string  `json:"slug"`
	Summary       string  `json:"summary"`
	Content       string  `json:"content"`
	AliasesText   *string `json:"aliases_text"`
	AliasesIsNull bool    `json:"aliases_is_null"`
}

// Count measurement statements independently of omitted production proof work.
type wikiProbeCountingTx struct {
	pgx.Tx
	statements int
}

func (tx *wikiProbeCountingTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tx.statements++
	return tx.Tx.Exec(ctx, sql, args...)
}
func (tx *wikiProbeCountingTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	tx.statements++
	return tx.Tx.Query(ctx, sql, args...)
}
func (tx *wikiProbeCountingTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	tx.statements++
	return tx.Tx.QueryRow(ctx, sql, args...)
}

func wikiProbeHydrate(t *testing.T, parent context.Context, tx pgx.Tx, table string, ids []int32) []wikiProbeProjected {
	t.Helper()
	out := make([]wikiProbeProjected, 0, len(ids))
	ctx := WithWikiInteractiveRead(parent, "https://probe.invalid")
	visible := map[string]*types.WikiPage{"anchor": {Slug: "anchor", KnowledgeBaseID: "synthetic-kb"}}
	for begin := 0; begin < len(ids); begin += 64 {
		end := begin + 64
		if end > len(ids) {
			end = len(ids)
		}
		qctx, cancel := context.WithTimeout(ctx, wikiProbeQueryTimeout)
		rows, err := tx.Query(qctx, `SELECT id,title,slug,summary,content,aliases::text,aliases IS NULL FROM `+table+` WHERE id=ANY($1::int[]) ORDER BY id`, ids[begin:end])
		wikiProbeCheck(t, err, "hydrate bounded R batch")
		defer cancel()
		defer rows.Close()
		for rows.Next() {
			var row wikiProbeProjected
			wikiProbeCheck(t, rows.Scan(&row.ID, &row.Title, &row.Slug, &row.Summary, &row.Content, &row.AliasesText, &row.AliasesIsNull), "R body scan")
			page := &types.WikiPage{KnowledgeBaseID: "synthetic-kb", Title: row.Title, Slug: row.Slug, Summary: row.Summary, Content: row.Content}
			if row.AliasesText != nil && *row.AliasesText != "null" {
				wikiProbeCheck(t, json.Unmarshal([]byte(*row.AliasesText), &page.Aliases), "fixture aliases")
			}
			clean, err := ProjectWikiPageEndpointsInContext(qctx, page, visible)
			wikiProbeCheck(t, err, "fixture projection")
			row.Title, row.Summary, row.Content = clean.Title, clean.Summary, clean.Content
			if !row.AliasesIsNull && row.AliasesText != nil && *row.AliasesText != "null" {
				// Fixture aliases are unchanged; retain native JSONB text spacing.
				for i := range clean.Aliases {
					if clean.Aliases[i] != page.Aliases[i] {
						t.Fatal("unexpected fixture alias rewrite")
					}
				}
			}
			out = append(out, row)
		}
		err = rows.Err()
		rows.Close()
		cancel()
		wikiProbeCheck(t, err, "hydrate iteration")
	}
	if len(out) != len(ids) {
		t.Fatal("R hydration incomplete")
	}
	return out
}

func wikiProbeOperators(t *testing.T, ctx context.Context, tx pgx.Tx, table, class, payload string, p wikiProbeProfile) {
	t.Helper()
	// One JSONB parameter, direct pgx with no query/body logger. Never log payload
	// or full server errors. FTS, wildcard ILIKE, POSIX regex and newline literal
	// operators are byte-for-byte SQL forms of the existing paths where measured.
	ephemeral := `jsonb_to_recordset($1::jsonb) AS p(id integer,title text,slug text,summary text,content text,aliases_text text,aliases_is_null boolean)`
	tests := []struct {
		name, query, native, projected string
		expected                       func() int64
	}{
		{"simple_fts", "probehit", `to_tsvector('simple',coalesce(title,'')||' '||coalesce(content,'')) @@ plainto_tsquery('simple',$2)`, ``, func() int64 { return int64(p.n / 997) }},
		{"list_fts_alias_deletion", "foobar", `(to_tsvector('simple',coalesce(title,'')||' '||coalesce(content,'')) @@ plainto_tsquery('simple',$2) OR aliases::text ILIKE '%'||$2||'%')`, `(to_tsvector('simple',coalesce(title,'')||' '||coalesce(content,'')) @@ plainto_tsquery('simple',$2) OR (CASE WHEN aliases_is_null THEN NULL ELSE aliases_text END) ILIKE '%'||$2||'%')`, func() int64 {
			if p.density == "" {
				return int64(p.uncertain)
			}
			return 0
		}},
		{"alias_wildcard", "alias_marker", `aliases::text ILIKE '%'||$2||'%'`, `(CASE WHEN aliases_is_null THEN NULL ELSE aliases_text END) ILIKE '%'||$2||'%'`, func() int64 { return int64((p.n + 2) / 4) }},
		{"alias_json_null", "null", `aliases::text ILIKE '%'||$2||'%'`, `(CASE WHEN aliases_is_null THEN NULL ELSE aliases_text END) ILIKE '%'||$2||'%'`, func() int64 { return int64((p.n + 3) / 4) }},
		{"posix_boundary", "foobar$", `title ~* $2 OR slug ~* $2 OR summary ~* $2 OR content ~* $2`, ``, func() int64 {
			if p.density == "" {
				return int64(p.uncertain)
			}
			return 0
		}},
		{"literal_newline", "summarytail\n", `strpos(lower(title||chr(10)||summary||chr(10)||content),lower($2))>0`, ``, func() int64 { return int64(p.n) }},
		{"hidden_only", "hiddenneedle", `strpos(lower(title||chr(10)||summary||chr(10)||content),lower($2))>0`, ``, func() int64 { return 0 }},
	}
	for _, op := range tests {
		if op.projected == "" {
			op.projected = op.native
		}
		native := strings.ReplaceAll(op.native, "$2", "$1")
		wikiProbeExplain(t, ctx, tx, table, op.name+"_raw_control", `SELECT id FROM `+table+` p WHERE `+native, op.query)
		// Keep $1 bound even for native U. This intentionally measures the same
		// request transport while U is evaluated against its indexed raw relation.
		uSQL := `SELECT id FROM ` + table + ` p WHERE ` + class + ` AND (` + op.native + `) AND $1::jsonb IS NOT NULL`
		rSQL := `SELECT id FROM ` + ephemeral + ` WHERE ` + op.projected
		wikiProbeExplain(t, ctx, tx, table, op.name+"_u", uSQL, payload, op.query)
		wikiProbeExplain(t, ctx, tx, table, op.name+"_projected_r", rSQL, payload, op.query)
		// Exact ID parity against fixture-generation rules, not only a count.
		expectedWhere := "false"
		switch op.name {
		case "simple_fts":
			expectedWhere = "id%997=0"
		case "alias_wildcard":
			expectedWhere = "id%4=2"
		case "alias_json_null":
			expectedWhere = "id%4=1"
		case "literal_newline":
			expectedWhere = "true"
		case "posix_boundary", "list_fts_alias_deletion":
			if p.density == "" {
				expectedWhere = fmt.Sprintf("id<=%d", p.uncertain)
			}
		}
		var actual, mismatches int64
		wikiProbeScan(t, ctx, tx, `WITH matched AS MATERIALIZED (`+uSQL+` UNION ALL `+rSQL+`), expected AS (SELECT id FROM `+table+` WHERE `+expectedWhere+`)
		 SELECT (SELECT count(*) FROM matched), (SELECT count(*) FROM ((SELECT id FROM matched EXCEPT SELECT id FROM expected) UNION ALL (SELECT id FROM expected EXCEPT SELECT id FROM matched)) difference)`, []any{payload, op.query}, &actual, &mismatches)
		if actual != op.expected() {
			t.Fatalf("operator %s synthetic projected count mismatch: got %d want %d", op.name, actual, op.expected())
		}
		if mismatches != 0 {
			t.Fatalf("operator %s synthetic projected ID mismatch: %d", op.name, mismatches)
		}
		wikiProbeLog(t, map[string]any{"event": "operator_count", "operator": op.name, "projected_union_rows": actual, "expected_synthetic_rows": op.expected()})
	}
}

// Retain numeric plan/buffer/operator cardinalities and structural names only.
// PostgreSQL filter/index conditions may contain parameter text: omit them.
func wikiProbeSanitizePlan(v any) any {
	switch value := v.(type) {
	case []any:
		out := make([]any, 0, len(value))
		for _, child := range value {
			out = append(out, wikiProbeSanitizePlan(child))
		}
		return out
	case map[string]any:
		out := map[string]any{}
		for key, child := range value {
			switch child.(type) {
			case float64, bool:
				out[key] = child
				continue
			}
			switch key {
			case "Plan", "Plans", "Triggers":
				out[key] = wikiProbeSanitizePlan(child)
			case "Node Type", "Relation Name", "Index Name", "Scan Direction", "Join Type", "Strategy":
				out[key] = child
			}
		}
		return out
	default:
		return nil
	}
}

func wikiProbeExplain(t *testing.T, parent context.Context, tx pgx.Tx, table, label, sql string, args ...any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, wikiProbeQueryTimeout)
	defer cancel()
	// pg_statio counters are cumulative/nontransactional and may lag; EXPLAIN
	// inclusive buffers are authoritative and must not be summed across nodes.
	before := wikiProbeIO(t, ctx, tx, table)
	start := time.Now()
	var raw []byte
	err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE,BUFFERS,FORMAT JSON) "+sql, args...).Scan(&raw)
	wikiProbeCheck(t, err, "EXPLAIN "+label)
	elapsed := float64(time.Since(start).Microseconds()) / 1000
	after := wikiProbeIO(t, ctx, tx, table)
	var plan any
	wikiProbeCheck(t, json.Unmarshal(raw, &plan), "decode EXPLAIN")
	wikiProbeLog(t, map[string]any{"event": "explain", "query": label, "elapsed_ms": elapsed, "plan": wikiProbeSanitizePlan(plan), "io_before": before, "io_after": after, "io_caveat": "cumulative collector counters may lag including zero deltas; not per-query attribution; EXPLAIN inclusive buffers are authoritative"})
}

// Per-relation heap/index/TOAST/index-on-TOAST counters, separate from the
// inclusive EXPLAIN node buffers. Clearing the reader's statistics snapshot
// neither resets server counters nor forces a cache flush or collector update.
func wikiProbeIO(t *testing.T, ctx context.Context, tx pgx.Tx, table string) map[string]int64 {
	t.Helper()
	_, err := tx.Exec(ctx, "SELECT pg_stat_clear_snapshot()")
	wikiProbeCheck(t, err, "clear local statistics snapshot")
	values := make([]int64, 8)
	err = tx.QueryRow(ctx, `SELECT coalesce(heap_blks_read,0),coalesce(heap_blks_hit,0),coalesce(idx_blks_read,0),coalesce(idx_blks_hit,0),coalesce(toast_blks_read,0),coalesce(toast_blks_hit,0),coalesce(tidx_blks_read,0),coalesce(tidx_blks_hit,0) FROM pg_statio_all_tables WHERE relid=$1::regclass`, table).
		Scan(&values[0], &values[1], &values[2], &values[3], &values[4], &values[5], &values[6], &values[7])
	wikiProbeCheck(t, err, "heap/index/TOAST buffer counters")
	out := map[string]int64{}
	for i, key := range []string{"heap_read", "heap_hit", "index_read", "index_hit", "toast_read", "toast_hit", "toast_index_read", "toast_index_hit"} {
		out[key] = values[i]
	}
	return out
}
func wikiProbeScan(t *testing.T, parent context.Context, tx pgx.Tx, sql string, args []any, dest ...any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, wikiProbeQueryTimeout)
	defer cancel()
	wikiProbeCheck(t, tx.QueryRow(ctx, sql, args...).Scan(dest...), "private scalar query")
}
func wikiProbeExec(t *testing.T, conn *pgx.Conn, sql string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wikiProbeQueryTimeout)
	defer cancel()
	_, err := conn.Exec(ctx, sql)
	wikiProbeCheck(t, err, "private fixture DDL")
}

// A private fixture transaction bounds the entire setup unit to three minutes.
// SET LOCAL restores the connection's hard 60s statement limit on commit or
// rollback; the session's 5s lock limit is unchanged. No measured SQL runs here.
func wikiProbeFixtureSetup(t *testing.T, conn *pgx.Conn, stage string, setup func(context.Context, pgx.Tx) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wikiProbeFixtureTimeout)
	defer cancel()
	tx, err := conn.Begin(ctx)
	wikiProbeCheck(t, err, "begin fixture setup")
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_ = tx.Rollback(cleanupCtx)
	}()
	_, err = tx.Exec(ctx, "SET LOCAL statement_timeout = '180000'")
	wikiProbeCheck(t, err, "bound fixture setup statement")
	wikiProbeCheck(t, setup(ctx, tx), stage)
	wikiProbeCheck(t, tx.Commit(ctx), "commit fixture setup")
}
func wikiProbeCheck(t *testing.T, err error, stage string) {
	t.Helper()
	if err != nil {
		var pgErr *pgconn.PgError
		code := ""
		if errors.As(err, &pgErr) {
			code = pgErr.Code
		}
		t.Fatalf("private probe failed at %s (type %T, SQLSTATE %s, cancelled %t, deadline %t; SQL/row/DSN omitted)", stage, err, code, errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded))
	}
}
func wikiProbeLog(t *testing.T, value any) {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatal("metric encoding failed")
	}
	t.Log(string(b))
}
