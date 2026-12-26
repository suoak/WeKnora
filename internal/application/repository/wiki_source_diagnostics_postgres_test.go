//go:build integration

package repository

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// No SKIP: a missing opt-in, missing DSN, operator DSN, or non-*_test database
// fails before fixture writes. Every fixture connection has a private schema.
func TestWikiSourceDiagnosticPostgres(t *testing.T) {
	dsn := os.Getenv("WIKI_DIAG_TEST_DSN")
	if dsn == "" || os.Getenv("WIKI_DIAG_TEST_ALLOW_ISOLATED_PG") != "1" || dsn == os.Getenv("WIKI_DIAG_POSTGRES_DSN") {
		t.Fatal("isolated PostgreSQL test prerequisites absent or unsafe")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal("cannot open isolated test database")
	}
	defer admin.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	var database string
	if err = admin.QueryRowContext(ctx, "SELECT current_database()").Scan(&database); err != nil || !strings.HasSuffix(database, "_test") {
		t.Fatal("database must end in _test")
	}
	schema := "wiki_diag_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err = admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal("cannot create isolated schema")
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if _, e := admin.ExecContext(cleanup, "DROP SCHEMA "+schema+" CASCADE"); e != nil {
			t.Error("isolated schema cleanup failed")
		}
	}()
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid isolated test DSN")
	}
	if config.RuntimeParams == nil {
		config.RuntimeParams = map[string]string{}
	}
	config.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*config)
	db.SetMaxOpenConns(2)
	defer db.Close()
	exec := func(t *testing.T, query string, args ...any) {
		t.Helper()
		if _, e := db.ExecContext(ctx, query, args...); e != nil {
			t.Fatal("fixture SQL failed")
		}
	}
	// Minimal queried columns; task queue types/defaults/indexes match 000041.
	// Span identity/indexes match 000055, name width matches 000066. There is
	// deliberately NO dedup_key index or planner GUC to hide the real scan cost.
	for _, ddl := range []string{
		`CREATE TABLE tenants(id bigint PRIMARY KEY,status text,deleted_at timestamptz)`,
		`CREATE TABLE knowledge_bases(id varchar(64) PRIMARY KEY,tenant_id bigint,deleted_at timestamptz)`,
		`CREATE TABLE knowledges(id varchar(64) PRIMARY KEY,tenant_id bigint,knowledge_base_id varchar(64),parse_status text,summary_status text,pending_subtasks_count int,updated_at timestamptz,deleted_at timestamptz,content text,private_owner text,revoked bool,hold bool)`,
		`CREATE TABLE task_pending_ops(id bigserial PRIMARY KEY,tenant_id bigint NOT NULL,task_type varchar(64) NOT NULL,scope varchar(32) NOT NULL,scope_id varchar(64) NOT NULL,op varchar(32) NOT NULL,dedup_key varchar(128) NOT NULL DEFAULT '',payload jsonb NOT NULL DEFAULT '{}'::jsonb,fail_count int NOT NULL DEFAULT 0,enqueued_at timestamptz NOT NULL DEFAULT now(),claimed_at timestamptz)`,
		`CREATE INDEX idx_task_pending_ops_scope ON task_pending_ops(task_type,scope,scope_id,id)`,
		`CREATE INDEX idx_task_pending_ops_tenant ON task_pending_ops(tenant_id)`,
		`CREATE TABLE knowledge_processing_spans(id bigserial PRIMARY KEY,knowledge_id varchar(64) NOT NULL,attempt int NOT NULL DEFAULT 1,span_id varchar(64) NOT NULL,parent_span_id varchar(64),kind varchar(16) NOT NULL,name varchar(255) NOT NULL,status varchar(16) NOT NULL,started_at timestamptz,finished_at timestamptz,CONSTRAINT uq_kpspan_attempt_span UNIQUE(knowledge_id,attempt,span_id))`,
		`CREATE INDEX idx_kpspan_knowledge_attempt ON knowledge_processing_spans(knowledge_id,attempt)`,
		`CREATE INDEX idx_kpspan_status_started ON knowledge_processing_spans(status,started_at)`,
		`CREATE INDEX idx_kpspan_parent ON knowledge_processing_spans(parent_span_id) WHERE parent_span_id IS NOT NULL`,
	} {
		exec(t, ddl)
	}
	s := diagnosticTestScope
	exec(t, `INSERT INTO tenants VALUES($1,'active',NULL)`, s.Tenant)
	exec(t, `INSERT INTO knowledge_bases VALUES($1,$2,NULL)`, s.KB, s.Tenant)
	const canary = "SECRET-body-title-url-prompt-key"
	exec(t, `INSERT INTO knowledges VALUES($1,$2,$3,'finalizing','completed',1,now(),NULL,$4,'private-owner',true,true)`, s.Source, s.Tenant, s.KB, canary)
	exec(t, `INSERT INTO task_pending_ops(tenant_id,scope,scope_id,task_type,op,dedup_key,payload,claimed_at) VALUES($1,'knowledge_base',$2,'wiki:ingest','ingest',$3,$4,now())`, s.Tenant, s.KB, s.Source, `{"attempt":1,"prompt":"`+canary+`"}`)
	exec(t, `INSERT INTO task_pending_ops(tenant_id,scope,scope_id,task_type,op,dedup_key) SELECT $1,'knowledge_base','other-kb','wiki:ingest','ingest','other-'||n FROM generate_series(1,5000)n`, s.Tenant)
	exec(t, `INSERT INTO task_pending_ops(tenant_id,scope,scope_id,task_type,op,dedup_key) SELECT $1,'knowledge_base',$2,'wiki:ingest','ingest','same-kb-other-'||n FROM generate_series(1,1000)n`, s.Tenant, s.KB)
	exec(t, `INSERT INTO knowledge_processing_spans(knowledge_id,attempt,span_id,kind,name,status,started_at,finished_at) SELECT $1,1,'page-'||n,'subspan','postprocess.wiki.page['||n||']','done',now(),now()-interval '1 hour' FROM generate_series(1,129)n`, s.Source)
	// Exactly fitSpanName's rune-aware storage shape; suffix lacks a closing ].
	raw := "postprocess.wiki.page[" + strings.Repeat("\u4e2d", 400) + "]"
	sum := sha256.Sum256([]byte(raw))
	suffix := fmt.Sprintf("~%x", sum[:4])
	truncated := string([]rune(raw)[:255-len([]rune(suffix))]) + suffix
	if len([]rune(truncated)) != 255 || len(truncated) <= 255 || strings.HasSuffix(truncated, "]") {
		t.Fatal("fixture must exercise multibyte rune-aware truncation")
	}
	finished := time.Now().UTC().Truncate(time.Microsecond)
	exec(t, `INSERT INTO knowledge_processing_spans(knowledge_id,attempt,span_id,kind,name,status,started_at,finished_at) VALUES($1,1,'truncated-page','subspan',$2,'done',now(),$3)`, s.Source, truncated, finished)
	for i, name := range []string{"postprocess.wiki.pages[not-page]", "postprocess.wiki.pageant[not-page]", "postprocess.wiki.page", "postprocess.wiki.page_count"} {
		exec(t, `INSERT INTO knowledge_processing_spans(knowledge_id,attempt,span_id,kind,name,status,finished_at) VALUES($1,1,$2,'subspan',$3,'done',now()+interval '1 day')`, s.Source, fmt.Sprint("nonpage-", i), name)
	}
	exec(t, `INSERT INTO knowledge_processing_spans(knowledge_id,attempt,span_id,kind,name,status,finished_at) SELECT 'unrelated-'||n,1,'root','root','root','done',now()+interval '2 days' FROM generate_series(1,5000)n`)
	exec(t, `ANALYZE knowledge_processing_spans`)
	exec(t, `ANALYZE task_pending_ops`)
	t.Run("indexed_plan", func(t *testing.T) {
		for _, q := range []string{wikiDiagnosticSpanQuery("name LIKE 'postprocess.wiki%'"), wikiDiagnosticSpanQuery("name NOT LIKE 'postprocess.wiki%'"), `SELECT MAX(finished_at) FROM knowledge_processing_spans WHERE knowledge_id=$1 AND attempt=$2 AND name LIKE 'postprocess.wiki.page[%' AND status='done'`} {
			diagnosticAssertSpanIndex(t, ctx, db, q, s.Source, 1)
		}
	})
	var before string
	if err = db.QueryRowContext(ctx, `SELECT payload::text FROM task_pending_ops WHERE dedup_key=$1`, s.Source).Scan(&before); err != nil {
		t.Fatal("cannot snapshot original payload")
	}
	t.Run("truncated_page_and_nonpage", func(t *testing.T) {
		out := DiagnoseWikiSource(ctx, db, s, time.Second)
		encoded, _ := json.Marshal(out)
		if out.Status != "observed" || out.Document == nil || out.Document.NonWikiRootPresent || !out.Truncated["wiki_spans"] || out.LastCompletedPageSpanAt == nil || !out.LastCompletedPageSpanAt.Equal(finished) || strings.Contains(string(encoded), canary) || strings.Contains(string(encoded), "\u4e2d") {
			t.Fatal("bounded/truncated/private projection failed")
		}
		var longID int64
		if err = db.QueryRowContext(ctx, `SELECT id FROM knowledge_processing_spans WHERE span_id='truncated-page' AND knowledge_id=$1`, s.Source).Scan(&longID); err != nil {
			t.Fatal("missing long span")
		}
		found := false
		for _, sp := range out.WikiSpans {
			if sp.ID == longID {
				found = sp.Phase == "wiki_page"
			}
		}
		if !found {
			t.Fatal("truncated page not classified as a page")
		}
		var nonpageIDs []int64
		rows, e := db.QueryContext(ctx, `SELECT id FROM knowledge_processing_spans WHERE knowledge_id=$1 AND span_id LIKE 'nonpage-%'`, s.Source)
		if e != nil {
			t.Fatal("cannot select negative IDs")
		}
		for rows.Next() {
			var id int64
			if rows.Scan(&id) != nil {
				t.Fatal("negative ID scan failed")
			}
			nonpageIDs = append(nonpageIDs, id)
		}
		rows.Close()
		for _, sp := range out.WikiSpans {
			for _, id := range nonpageIDs {
				if sp.ID == id && sp.Phase == "wiki_page" {
					t.Fatal("nonpage classified as page")
				}
			}
		}
	})
	t.Run("cross_scope_and_liveness", func(t *testing.T) {
		for _, bad := range []WikiSourceDiagnosticScope{{Tenant: 10011, KB: s.KB, Source: s.Source}, {Tenant: s.Tenant, KB: uuid.NewString(), Source: s.Source}, {Tenant: s.Tenant, KB: s.KB, Source: uuid.NewString()}} {
			r := DiagnoseWikiSource(ctx, db, bad, time.Second)
			if r.Status != "unknown" || r.Document != nil {
				t.Fatal("cross-scope metadata leak")
			}
		}
		for _, tc := range []struct{ set, restore string }{{`UPDATE tenants SET status='inactive'`, `UPDATE tenants SET status='active'`}, {`UPDATE tenants SET deleted_at=now()`, `UPDATE tenants SET deleted_at=NULL`}, {`UPDATE knowledge_bases SET deleted_at=now()`, `UPDATE knowledge_bases SET deleted_at=NULL`}, {`UPDATE knowledges SET deleted_at=now()`, `UPDATE knowledges SET deleted_at=NULL`}} {
			exec(t, tc.set)
			r := DiagnoseWikiSource(ctx, db, s, time.Second)
			exec(t, tc.restore)
			if r.Status != "unknown" || r.Document != nil {
				t.Fatal("deleted/inactive scope exposed metadata")
			}
		}
	})
	t.Run("block_time_and_real_enums", func(t *testing.T) {
		exec(t, `UPDATE knowledges SET parse_status='cancelled'`)
		exec(t, `INSERT INTO task_pending_ops(tenant_id,scope,scope_id,task_type,op,payload) VALUES($1,'wiki_processing_state',$2,'wiki:state','state',$3)`, s.Tenant, s.KB, `{"reason":"strict_table_configuration_required","checked_at":"SECRET invalid date","retry_after":"2026-99-99"}`)
		r := DiagnoseWikiSource(ctx, db, s, time.Second)
		encoded, _ := json.Marshal(r)
		if r.Status != "observed" || r.Document.ParseStatus != "cancelled" || r.Block == nil || r.Block.Reason != "strict_table_configuration_required" || r.Block.CheckedAt != nil || r.Block.RetryAfter != nil || strings.Contains(string(encoded), "SECRET") {
			t.Fatal("malformed metadata corrupted snapshot")
		}
		exec(t, `DELETE FROM task_pending_ops WHERE task_type='wiki:state'`)
		exec(t, `UPDATE knowledges SET parse_status='finalizing'`)
	})
	t.Run("read_only_and_end_to_end_timeout", func(t *testing.T) {
		tx, e := diagnoseWikiSourceTx(ctx, db)
		if e != nil {
			t.Fatal("read-only transaction failed")
		}
		_, e = tx.ExecContext(ctx, `INSERT INTO tenants VALUES(9,'active',NULL)`)
		tx.Rollback()
		var state interface{ SQLState() string }
		if !errors.As(e, &state) || state.SQLState() != "25006" {
			t.Fatal("write not rejected specifically by READ ONLY")
		}
		lock, e := db.BeginTx(ctx, nil)
		if e != nil {
			t.Fatal("cannot start blocker")
		}
		defer lock.Rollback()
		if _, e = lock.ExecContext(ctx, `LOCK TABLE knowledges IN ACCESS EXCLUSIVE MODE`); e != nil {
			t.Fatal("cannot create isolated query blocker")
		}
		started := time.Now()
		r := DiagnoseWikiSource(ctx, db, s, 60*time.Millisecond)
		if r.Status != "unknown" || r.Document != nil || r.Unknowns[len(r.Unknowns)-1] != "read_timeout" || time.Since(started) > 2*time.Second {
			t.Fatal("end-to-end diagnostic deadline failed")
		}
	})
	var after string
	if err = db.QueryRowContext(ctx, `SELECT payload::text FROM task_pending_ops WHERE dedup_key=$1`, s.Source).Scan(&after); err != nil || before != after {
		t.Fatal("original op payload mutated")
	}
}

func diagnosticAssertSpanIndex(t *testing.T, ctx context.Context, db *sql.DB, query string, args ...any) {
	t.Helper()
	var raw []byte
	if err := db.QueryRowContext(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+query, args...).Scan(&raw); err != nil {
		t.Fatal("cannot explain exact reader query")
	}
	var plans []struct{ Plan map[string]any }
	if json.Unmarshal(raw, &plans) != nil || len(plans) != 1 {
		t.Fatal("invalid plan projection")
	}
	indexed := false
	var walk func(map[string]any)
	walk = func(node map[string]any) {
		if node["Relation Name"] == "knowledge_processing_spans" && node["Node Type"] == "Seq Scan" {
			t.Error("unrelated spans caused full table scan")
		}
		if name, ok := node["Index Name"].(string); ok && (name == "idx_kpspan_knowledge_attempt" || name == "uq_kpspan_attempt_span") {
			cond, _ := node["Index Cond"].(string)
			if strings.Contains(cond, "knowledge_id") && strings.Contains(cond, "attempt") {
				indexed = true
			}
		}
		if children, ok := node["Plans"].([]any); ok {
			for _, child := range children {
				if child, ok := child.(map[string]any); ok {
					walk(child)
				}
			}
		}
	}
	walk(plans[0].Plan)
	if !indexed {
		t.Fatal("exact source/attempt index missing from actual plan")
	}
}
