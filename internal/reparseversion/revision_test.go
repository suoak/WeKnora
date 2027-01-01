package reparseversion

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestRevisionClaimRollbackRequiresReconciliation(t *testing.T) {
	for _, mode := range []int64{1, 2} {
		t.Run(string(rune('0'+mode)), func(t *testing.T) {
			f := newSQLFixture(t, "file")
			token := sqlBegin(t, f, "new")
			sqlReady(t, f, token)
			f.fault.mode.Store(mode)
			f.fault.remaining.Store(1)
			if err := f.store.Publish(caller(f.scope, "writer"), token); !errors.Is(err, ErrUnknown) {
				t.Fatal(err)
			}
			if err := f.store.Publish(caller(f.scope, "writer"), token); !errors.Is(err, ErrUnknown) {
				t.Fatal("blind retry admitted", err)
			}
			if _, err := f.store.Begin(caller(f.scope, "writer"), f.scope, "next", "next-task"); !errors.Is(err, ErrUnknown) {
				t.Fatal("new work admitted", err)
			}
			authority := systemAuthority(token)
			authority.Receipt = token.Task
			decision, err := f.store.Reconcile(caller(f.scope, "system-reconciler"), token, authority)
			if err != nil || decision.Outcome != Rejected {
				t.Fatal(decision, err)
			}
			sqlRead(t, f, "old")
		})
	}
}

func TestRevisionRetainedReadsRequireCurrentAuthorityAndDeadline(t *testing.T) {
	f := newSQLFixture(t, "file")
	token := sqlBegin(t, f, "new")
	sqlReady(t, f, token)
	if err := f.store.Publish(caller(f.scope, "writer"), token); err != nil {
		t.Fatal(err)
	}
	if got, err := f.store.ReadRetained(caller(f.scope, "reader"), f.scope, "old"); !errors.Is(err, ErrRetention) || got.Outputs != nil {
		t.Fatal("missing retention granted", err)
	}
	if err := f.store.SetRetention(caller(f.scope, "system-reconciler"), f.scope, "old", time.Now().Add(time.Hour)); err != nil {
		t.Fatal("grant failed", err)
	}
	if got, err := f.store.ReadRetained(caller(f.scope, "reader"), f.scope, "old"); err != nil || got.Version != "old" || len(got.Outputs) != 300 {
		t.Fatal("retained read failed", err)
	}
	if got, err := f.store.ReadRetainedIndexed(caller(f.scope, "reader"), f.scope, "old", physical("old", true)); err != nil || len(got.Outputs) != 300 {
		t.Fatal(err)
	}
	f.index.mu.Lock()
	delete(f.index.rows, indexKey(f.scope, "old"))
	f.index.mu.Unlock()
	if got, err := f.store.ReadRetainedIndexed(caller(f.scope, "reader"), f.scope, "old", physical("old", true)); !errors.Is(err, ErrIndexMissing) || got.Outputs != nil {
		t.Fatal("old missing index fell back", err)
	}
	before := f.fault.bodyQueries.Load()
	if err := f.store.SetRetention(caller(f.scope, "system-reconciler"), f.scope, "old", time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if got, err := f.store.ReadRetained(caller(f.scope, "reader"), f.scope, "old"); !errors.Is(err, ErrRetention) || got.Outputs != nil {
		t.Fatal("expired retained version readable", err)
	}
	if before != f.fault.bodyQueries.Load() {
		t.Fatal("expired read loaded body")
	}
	if err := f.store.SetAccess(caller(f.scope, "system-reconciler"), f.scope, false, false); err != nil {
		t.Fatal(err)
	}
	if got, err := f.store.ReadRetained(caller(f.scope, "reader"), f.scope, "old"); !errors.Is(err, ErrRevoked) || got.Outputs != nil {
		t.Fatal("retention restored revoked access", err)
	}
}

func TestRevisionBootstrapCollisionIsStale(t *testing.T) {
	f := newSQLFixture(t, "file")
	other := f.scope
	other.Tenant++
	if err := f.store.Bootstrap(caller(other, "system-reconciler"), other, "old", fixture("other")); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	var count int
	if err := f.db.QueryRow(`SELECT count(*) FROM rv_documents WHERE tenant_id=8`).Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
}

func TestRevisionRollbackAcknowledgementLossRequiresReconcile(t *testing.T) {
	f := newSQLFixture(t, "file")
	token := sqlBegin(t, f, "new")
	sqlReady(t, f, token)
	f.index.mu.Lock()
	delete(f.index.rows, indexKey(f.scope, "new"))
	f.index.mu.Unlock()
	f.fault.rollbackFault.Store(true)
	if err := f.store.Publish(caller(f.scope, "writer"), token); !errors.Is(err, ErrUnknown) {
		t.Fatal("rollback unknown misclassified", err)
	}
	if err := f.store.Publish(caller(f.scope, "writer"), token); !errors.Is(err, ErrUnknown) {
		t.Fatal("rollback unknown retried", err)
	}
	authority := systemAuthority(token)
	authority.Receipt = token.Task
	if decision, err := f.store.Reconcile(caller(f.scope, "system-reconciler"), token, authority); err != nil || decision.Outcome != Rejected {
		t.Fatal(decision, err)
	}
	sqlRead(t, f, "old")
}

func TestRevisionBoundedIdentifiers(t *testing.T) {
	for _, bad := range []string{"a/b", "..", "a..b", " a", "a b", "a\n", strings.Repeat("a", 129)} {
		t.Run(strings.ReplaceAll(bad, "\n", "newline"), func(t *testing.T) {
			f := newSQLFixture(t, "file")
			if _, err := f.store.Begin(caller(f.scope, "writer"), f.scope, bad, "task"); err == nil {
				t.Fatal("unsafe version accepted")
			}
			if _, err := f.store.Begin(caller(f.scope, "writer"), f.scope, "safe", bad); err == nil {
				t.Fatal("unsafe task accepted")
			}
		})
	}
}

func TestRevisionIdentifierBoundaryAndStorageFailures(t *testing.T) {
	f := newSQLFixture(t, "file")
	if _, err := f.store.Begin(caller(f.scope, "writer"), f.scope, strings.Repeat("v", 128), strings.Repeat("t", 128)); err != nil {
		t.Fatal("128-byte boundary rejected", err)
	}
	if _, err := f.db.Exec(`ALTER TABLE rv_versions RENAME TO broken_versions`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Begin(caller(f.scope, "writer"), f.scope, "next", "task"); !errors.Is(err, ErrStorage) {
		t.Fatal("storage error classified as conflict", err)
	}
	other := f.scope
	other.Tenant++
	if err := f.store.Bootstrap(caller(other, "system-reconciler"), other, "other", fixture("other")); !errors.Is(err, ErrStorage) {
		t.Fatal("bootstrap storage failure misclassified", err)
	}
}

func TestRevisionReadyBarrierSurvivesAnotherStore(t *testing.T) {
	f := newSQLFixture(t, "file")
	token := sqlBegin(t, f, "new")
	sqlReady(t, f, token)
	reopened, err := NewSQLStore(f.db, sqliteOptions(), SQLiteFixture, f.auth, f.index)
	if err != nil {
		t.Fatal(err)
	}
	if err := reopened.Publish(caller(f.scope, "writer"), token); !errors.Is(err, ErrUnknown) {
		t.Fatal("new instance reconstructed admission", err)
	}
	if _, err := reopened.Begin(caller(f.scope, "writer"), f.scope, "next", "next"); !errors.Is(err, ErrUnknown) {
		t.Fatal("new store bypassed barrier", err)
	}
	authority := systemAuthority(token)
	authority.Receipt = token.Task
	if _, err := reopened.Reconcile(caller(f.scope, "system-reconciler"), token, authority); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Publish(caller(f.scope, "writer"), token); !errors.Is(err, ErrStale) {
		t.Fatal("old admission revived rejected task", err)
	}
}

func TestRevisionRetentionDeniesCandidatesAndLongGrants(t *testing.T) {
	f := newSQLFixture(t, "manual")
	token := sqlBegin(t, f, "new")
	sqlStage(t, f, token)
	if err := f.store.SetRetention(caller(f.scope, "system-reconciler"), f.scope, "new", time.Now().Add(time.Hour)); !errors.Is(err, ErrRetention) {
		t.Fatal("candidate retained", err)
	}
	if err := f.store.SetRetention(caller(f.scope, "system-reconciler"), f.scope, "old", time.Now().Add(31*24*time.Hour)); !errors.Is(err, ErrRetention) {
		t.Fatal("unbounded retention", err)
	}
	if err := f.store.SetRetention(caller(f.scope, "writer"), f.scope, "old", time.Now().Add(time.Hour)); !errors.Is(err, ErrRevoked) {
		t.Fatal("writer set retention", err)
	}
	if got, err := f.store.ReadRetained(caller(f.scope, "reader"), f.scope, "new"); !errors.Is(err, ErrRetention) || got.Outputs != nil {
		t.Fatal("candidate body exposed", err)
	}
	disabled, err := NewSQLStore(nil, Options{}, SQLiteFixture, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := disabled.ReadRetained(caller(f.scope, "reader"), f.scope, "old"); !errors.Is(err, ErrDisabled) {
		t.Fatal("history enabled by default", err)
	}
}

func TestRevisionNamespaceLengthBoundary(t *testing.T) {
	opts := sqliteOptions()
	opts.External.Namespace = strings.Repeat("a", 128) + "/" + strings.Repeat("b", 128) + "/" + strings.Repeat("c", 128) + "/" + strings.Repeat("d", 125)
	f := newSQLFixture(t, "file")
	if _, err := NewSQLStore(f.db, opts, SQLiteFixture, f.auth, f.index); err != nil {
		t.Fatal("512-byte namespace rejected", err)
	}
	for _, namespace := range []string{opts.External.Namespace + "d", "/external", "external/", "a/../b", "a//b", "a\\b"} {
		opts.External.Namespace = namespace
		if _, err := NewSQLStore(f.db, opts, SQLiteFixture, f.auth, f.index); !errors.Is(err, ErrCapability) {
			t.Fatal("unsafe namespace accepted", err)
		}
	}
}
