//go:build integration

package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// This opt-in test fails (never skips) without an explicitly isolated test DB.
// It cannot use the operator/production DSN and requires a database *_test.
func TestWikiSourceDiagnosticPostgres(t *testing.T) {
	dsn := os.Getenv("WIKI_DIAG_TEST_DSN")
	if dsn == "" || os.Getenv("WIKI_DIAG_TEST_ALLOW_ISOLATED_PG") != "1" {
		t.Fatal("isolated PostgreSQL test prerequisites absent")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal("cannot open isolated test database")
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var database string
	if err = db.QueryRowContext(ctx, "SELECT current_database()").Scan(&database); err != nil || !strings.HasSuffix(database, "_test") {
		t.Fatal("database must end in _test")
	}
	schema := "wiki_diag_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err = db.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal("cannot create isolated schema")
	}
	defer func() {
		if _, err := db.ExecContext(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error("isolated schema cleanup failed")
		}
	}()
	if _, err = db.ExecContext(ctx, "SET search_path TO "+schema); err != nil {
		t.Fatal("cannot scope fixture")
	}
	ddl := []string{
		`CREATE TABLE tenants(id bigint PRIMARY KEY,status text,deleted_at timestamptz)`,
		`CREATE TABLE knowledge_bases(id text PRIMARY KEY,tenant_id bigint,deleted_at timestamptz)`,
		`CREATE TABLE knowledges(id text PRIMARY KEY,tenant_id bigint,knowledge_base_id text,parse_status text,summary_status text,pending_subtasks_count int,updated_at timestamptz,deleted_at timestamptz,content text,private_owner text,revoked bool,hold bool)`,
		`CREATE TABLE task_pending_ops(id bigserial PRIMARY KEY,tenant_id bigint,scope text,scope_id text,task_type text,op text,dedup_key text,payload jsonb,fail_count int,enqueued_at timestamptz,claimed_at timestamptz)`,
		`CREATE TABLE knowledge_processing_spans(id bigserial PRIMARY KEY,knowledge_id text,attempt int,kind text,name text,status text,started_at timestamptz,finished_at timestamptz)`,
		`CREATE INDEX ON knowledge_processing_spans(knowledge_id,attempt)`,
		`CREATE INDEX ON task_pending_ops(tenant_id,scope,scope_id,task_type,dedup_key)`,
	}
	for _, q := range ddl {
		if _, err = db.ExecContext(ctx, q); err != nil {
			t.Fatal("fixture DDL failed")
		}
	}
	s := diagnosticTestScope
	for _, q := range []string{`INSERT INTO tenants VALUES(10009,'active',NULL)`, `INSERT INTO knowledge_bases VALUES('` + s.KB + `',10009,NULL)`} {
		if _, err = db.ExecContext(ctx, q); err != nil {
			t.Fatal("fixture scope failed")
		}
	}
	const canary = "SECRET-body-title-url-prompt-key"
	if _, err = db.ExecContext(ctx, `INSERT INTO knowledges VALUES($1,$2,$3,'finalizing','completed',1,now(),NULL,$4,'private-owner',true,true)`, s.Source, s.Tenant, s.KB, canary); err != nil {
		t.Fatal("source fixture failed")
	}
	original := `{"attempt":1,"prompt":"` + canary + `"}`
	if _, err = db.ExecContext(ctx, `INSERT INTO task_pending_ops(tenant_id,scope,scope_id,task_type,op,dedup_key,payload,fail_count,enqueued_at,claimed_at) VALUES($1,'knowledge_base',$2,'wiki:ingest','ingest',$3,$4,0,now(),now())`, s.Tenant, s.KB, s.Source, original); err != nil {
		t.Fatal("op fixture failed")
	}
	if _, err = db.ExecContext(ctx, `INSERT INTO knowledge_processing_spans(knowledge_id,attempt,kind,name,status,started_at,finished_at) SELECT $1,1,'subspan','postprocess.wiki.page['||$2||']','done',now(),now() FROM generate_series(1,129)`, s.Source, canary); err != nil {
		t.Fatal("span fixture failed")
	}
	if _, err = db.ExecContext(ctx, `INSERT INTO knowledge_processing_spans(knowledge_id,attempt,kind,name,status) SELECT 'unrelated-'||n,1,'root','root','done' FROM generate_series(1,5000)n`); err != nil {
		t.Fatal("unrelated fixture failed")
	}
	var before string
	if err = db.QueryRowContext(ctx, "SELECT payload::text FROM task_pending_ops").Scan(&before); err != nil {
		t.Fatal("cannot snapshot payload")
	}
	out := DiagnoseWikiSource(ctx, db, s, time.Second)
	b, _ := json.Marshal(out)
	if out.Status != "observed" || out.Document.NonWikiRootPresent || !out.Truncated["wiki_spans"] || out.LastCompletedPageSpanAt == nil || strings.Contains(string(b), canary) {
		t.Fatal("bounded/private projection failed")
	}
	for _, bad := range []WikiSourceDiagnosticScope{{Tenant: 10011, KB: s.KB, Source: s.Source}, {Tenant: s.Tenant, KB: uuid.NewString(), Source: s.Source}, {Tenant: s.Tenant, KB: s.KB, Source: uuid.NewString()}} {
		r := DiagnoseWikiSource(ctx, db, bad, time.Second)
		if r.Status != "unknown" || r.Document != nil {
			t.Fatal("cross-scope metadata leak")
		}
	}
	var after string
	if err = db.QueryRowContext(ctx, "SELECT payload::text FROM task_pending_ops").Scan(&after); err != nil || before != after {
		t.Fatal("original payload mutated")
	}
	tx, err := diagnoseWikiSourceTx(ctx, db)
	if err != nil {
		t.Fatal("read-only transaction failed")
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO tenants VALUES(9,'active',NULL)")
	tx.Rollback()
	if err == nil {
		t.Fatal("database accepted write in diagnostic transaction")
	}
	short, stop := context.WithTimeout(ctx, 30*time.Millisecond)
	defer stop()
	tx, err = diagnoseWikiSourceTx(short, db)
	if err != nil {
		t.Fatal("timeout transaction failed")
	}
	_, err = tx.ExecContext(short, "SELECT pg_sleep(1)")
	tx.Rollback()
	if err == nil {
		t.Fatal("deadline failed")
	}
}
