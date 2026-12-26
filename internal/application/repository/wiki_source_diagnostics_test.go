package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

var diagnosticTestScope = WikiSourceDiagnosticScope{Tenant: 10009, KB: "913b0c7f-de48-4e8c-a198-5276c21d79e5", Source: "a3b7dc2a-e970-5267-9602-ed8633005c69"}

func diagnosticMockStart(t *testing.T) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, m, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Close()
		if err := m.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
	})
	m.ExpectBegin()
	m.ExpectExec("SET LOCAL statement_timeout = '8s'").WillReturnResult(sqlmock.NewResult(0, 0))
	m.ExpectExec("SET LOCAL lock_timeout = '2s'").WillReturnResult(sqlmock.NewResult(0, 0))
	return db, m
}
func diagnosticMockDocument(m sqlmock.Sqlmock, root bool) {
	now := time.Now().UTC()
	s := diagnosticTestScope
	m.ExpectQuery(`(?s)^SELECT k.parse_status,.*WHERE k.tenant_id=\$1 AND k.knowledge_base_id=\$2 AND k.id=\$3`).WithArgs(s.Tenant, s.KB, s.Source).WillReturnRows(sqlmock.NewRows([]string{"parse_status", "summary_status", "pending_subtasks_count", "updated_at"}).AddRow("finalizing", "completed", 1, now))
	m.ExpectQuery(`SELECT COALESCE\(MAX\(attempt\),0\).*knowledge_id=\$1`).WithArgs(s.Source).WillReturnRows(sqlmock.NewRows([]string{"attempt"}).AddRow(1))
	m.ExpectQuery(`(?s)SELECT EXISTS.*kind='root'.*name NOT LIKE`).WithArgs(s.Source, 1).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(root))
}
func diagnosticMockRemaining(m sqlmock.Sqlmock, spanCount int) {
	s := diagnosticTestScope
	now := time.Now().UTC()
	m.ExpectQuery(`(?s)^SELECT id,fail_count,.*dedup_key=\$3 ORDER BY id LIMIT 33`).WithArgs(s.Tenant, s.KB, s.Source).WillReturnRows(sqlmock.NewRows([]string{"id", "fail_count", "attempt", "enqueued_at", "claimed_at"}).AddRow(77, 0, 1, now, now))
	m.ExpectQuery(`(?s)^SELECT COALESCE\(LEFT\(payload->>'reason'.*task_type='wiki:state'.*LIMIT 1`).WithArgs(s.Tenant, s.KB).WillReturnRows(sqlmock.NewRows([]string{"reason", "checked_at", "retry_after", "dependency_fingerprint"}).AddRow("resolved", now, now, strings.Repeat("a", 64)))
	cols := []string{"id", "kind", "phase", "status", "started_at", "finished_at"}
	rows := sqlmock.NewRows(cols)
	for i := 0; i < spanCount; i++ {
		rows.AddRow(i+1, "stage", "embedding", "done", now, now)
	}
	m.ExpectQuery(`(?s)^SELECT id,kind,CASE.*name NOT LIKE 'postprocess.wiki%'.*LIMIT 129`).WithArgs(s.Source, 1).WillReturnRows(rows)
	m.ExpectQuery(`(?s)^SELECT id,kind,CASE.*AND name LIKE 'postprocess.wiki%'.*LIMIT 129`).WithArgs(s.Source, 1).WillReturnRows(sqlmock.NewRows(cols).AddRow(900, "subspan", "wiki_page", "running", now, nil))
	m.ExpectQuery(`(?s)^SELECT MAX\(finished_at\).*status='done'`).WithArgs(s.Source, 1).WillReturnRows(sqlmock.NewRows([]string{"max"}).AddRow(nil))
	m.ExpectCommit()
}
func TestWikiSourceDiagnosticBoundedRootlessHeartbeat(t *testing.T) {
	db, m := diagnosticMockStart(t)
	diagnosticMockDocument(m, false)
	diagnosticMockRemaining(m, 129)
	out := DiagnoseWikiSource(context.Background(), db, diagnosticTestScope, time.Second)
	if out.Status != "observed" || out.Document == nil || out.Document.NonWikiRootPresent || !out.Truncated["non_wiki_spans"] || len(out.NonWikiSpans) != 128 {
		t.Fatalf("unexpected projection: %+v", out)
	}
	if out.LastCompletedPageSpanAt != nil {
		t.Fatal("claim/heartbeat must not become page progress")
	}
	if len(out.Ops) != 1 || out.Ops[0].ID != 77 {
		t.Fatal("original identity missing")
	}
	if len(out.Unknowns) < 5 {
		t.Fatal("absence of queue/proof evidence must remain unknown")
	}
}
func TestWikiSourceDiagnosticErrorRedaction(t *testing.T) {
	db, m := diagnosticMockStart(t)
	const canary = "SECRET-title-prompt-key-https://private/SQL"
	m.ExpectQuery("SELECT k.parse_status").WithArgs(diagnosticTestScope.Tenant, diagnosticTestScope.KB, diagnosticTestScope.Source).WillReturnError(errors.New(canary))
	m.ExpectRollback()
	out := DiagnoseWikiSource(context.Background(), db, diagnosticTestScope, time.Second)
	b, _ := json.Marshal(out)
	if strings.Contains(string(b), canary) || out.Status != "unknown" || out.Document != nil || out.Unknowns[len(out.Unknowns)-1] != "read_failed" {
		t.Fatal("unsafe/inaccurate error projection")
	}
}
func TestWikiSourceDiagnosticInvalidScopeNeverQueries(t *testing.T) {
	db, m, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range []WikiSourceDiagnosticScope{{}, {Tenant: 1, KB: "secret-url", Source: "prompt"}} {
		out := DiagnoseWikiSource(context.Background(), db, s, time.Second)
		if out.Scope != (WikiSourceDiagnosticScope{}) || out.Status != "unknown" {
			t.Fatal("invalid scope escaped")
		}
	}
	if err = m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
func TestWikiSourceDiagnosticMissingScopeAndRollback(t *testing.T) {
	db, m := diagnosticMockStart(t)
	m.ExpectQuery("SELECT k.parse_status").WillReturnError(sql.ErrNoRows)
	m.ExpectRollback()
	out := DiagnoseWikiSource(context.Background(), db, diagnosticTestScope, time.Second)
	if out.Document != nil || out.Unknowns[len(out.Unknowns)-1] != "scope_not_found" {
		t.Fatal("scope mismatch exposed metadata")
	}
}
func TestWikiSourceDiagnosticClosedStrings(t *testing.T) {
	const canary = "SECRET-title-url-prompt-key"
	if diagnosticEnum(canary, "resolved") != "unknown" || diagnosticFingerprint(canary) != "unknown" {
		t.Fatal("unsafe scalar")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if diagnosticReadReason(ctx, errors.New(canary)) != "read_canceled" {
		t.Fatal("cancellation lost")
	}
}

type diagnosticStateError struct{ state string }

func (e diagnosticStateError) Error() string    { return "SECRET SQL error" }
func (e diagnosticStateError) SQLState() string { return e.state }
func TestWikiSourceDiagnosticSQLTimeoutClass(t *testing.T) {
	for _, tc := range []struct{ state, want string }{{"57014", "read_timeout"}, {"55P03", "read_lock_timeout"}, {"XX000", "read_failed"}} {
		if diagnosticReadReason(context.Background(), diagnosticStateError{tc.state}) != tc.want {
			t.Fatal("backend timeout class lost")
		}
	}
}
