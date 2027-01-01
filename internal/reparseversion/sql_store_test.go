package reparseversion

import (
	"context"
	"database/sql"
	"database/sql/driver"
	_ "embed"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mattn/go-sqlite3"
)

//go:embed testdata/schema.sql
var syntheticSchema string

type syntheticCaller struct {
	scope     Scope
	principal string
}
type syntheticCallerKey struct{}

func caller(scope Scope, principal string) context.Context {
	return context.WithValue(context.Background(), syntheticCallerKey{}, syntheticCaller{scope, principal})
}

type fixtureAuthorizer struct {
	calls            atomic.Int64
	writeCalls       atomic.Int64
	blockWriteCall   atomic.Int64
	blocked, release chan struct{}
}

type authorizerFunc func(context.Context, *sql.Tx, Scope, Permission) (string, error)

func (f authorizerFunc) Authorize(ctx context.Context, tx *sql.Tx, scope Scope, action Permission) (string, error) {
	return f(ctx, tx, scope, action)
}

func (a *fixtureAuthorizer) Authorize(ctx context.Context, _ *sql.Tx, scope Scope, action Permission) (string, error) {
	a.calls.Add(1)
	if action == WritePermission && a.blockWriteCall.Load() > 0 && a.writeCalls.Add(1) == a.blockWriteCall.Load() {
		close(a.blocked)
		select {
		case <-a.release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	grant, ok := ctx.Value(syntheticCallerKey{}).(syntheticCaller)
	if !ok || grant.scope != scope {
		return "", ErrRevoked
	}
	if grant.principal == "system-reconciler" {
		return grant.principal, nil
	}
	if grant.principal == "writer" && (action == ReadPermission || action == WritePermission) {
		return grant.principal, nil
	}
	if grant.principal == "reader" && action == ReadPermission {
		return grant.principal, nil
	}
	return "", ErrRevoked
}

type fixtureIndex struct {
	mu     sync.Mutex
	rows   map[string]IndexProbe
	caps   IndexCapabilities
	probes atomic.Int64
}

func indexKey(scope Scope, version string) string { return encode(scope) + "/" + version }
func (i *fixtureIndex) Capabilities(context.Context, IndexTarget) (IndexCapabilities, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.caps, nil
}
func (i *fixtureIndex) Probe(_ context.Context, wanted IndexProbe) error {
	i.probes.Add(1)
	i.mu.Lock()
	defer i.mu.Unlock()
	stored, ok := i.rows[indexKey(wanted.Scope, wanted.Version)]
	if !ok || stored.Target != wanted.Target || stored.Digest != wanted.Digest || !sameStringIDs(stored.IDs, wanted.IDs) {
		return ErrIndexMissing
	}
	return nil
}
func sameStringIDs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	set := map[string]bool{}
	for _, id := range a {
		if set[id] {
			return false
		}
		set[id] = true
	}
	for _, id := range b {
		if !set[id] {
			return false
		}
		delete(set, id)
	}
	return len(set) == 0
}
func (i *fixtureIndex) seed(scope Scope, version string, rows []Output) {
	digest, _ := manifest(rows)
	ids := make([]string, len(rows))
	for n := range rows {
		ids[n] = rows[n].ID
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.rows[indexKey(scope, version)] = IndexProbe{Scope: scope, Version: version, Target: physical(version, true), Digest: digest, IDs: ids}
}

// This driver runs actual temporary SQLite transactions. Only Commit's return
// path is faulted; the database genuinely commits or rolls back first.
type commitFault struct {
	rollbackFault atomic.Bool
	remaining     atomic.Int64
	mode          atomic.Int64
	bodyQueries   atomic.Int64
}
type faultDriver struct {
	base  driver.Driver
	fault *commitFault
}
type faultConn struct {
	driver.Conn
	fault *commitFault
}
type faultTx struct {
	driver.Tx
	fault *commitFault
}

func (tx *faultTx) Rollback() error {
	err := tx.Tx.Rollback()
	if tx.fault.rollbackFault.Swap(false) {
		return errors.New("synthetic rollback acknowledgement lost")
	}
	return err
}

func (d faultDriver) Open(name string) (driver.Conn, error) {
	c, e := d.base.Open(name)
	if e != nil {
		return nil, e
	}
	return &faultConn{c, d.fault}, nil
}
func (c *faultConn) Begin() (driver.Tx, error) {
	tx, e := c.Conn.Begin()
	if e != nil {
		return nil, e
	}
	return &faultTx{tx, c.fault}, nil
}
func (c *faultConn) BeginTx(ctx context.Context, options driver.TxOptions) (driver.Tx, error) {
	if supported, ok := c.Conn.(driver.ConnBeginTx); ok {
		tx, err := supported.BeginTx(ctx, options)
		if err != nil {
			return nil, err
		}
		return &faultTx{tx, c.fault}, nil
	}
	return c.Begin()
}
func (c *faultConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if supported, ok := c.Conn.(driver.ExecerContext); ok {
		return supported.ExecContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}
func (c *faultConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "digest,payload") {
		c.fault.bodyQueries.Add(1)
	}
	if supported, ok := c.Conn.(driver.QueryerContext); ok {
		return supported.QueryContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}
func (tx *faultTx) Commit() error {
	remaining := tx.fault.remaining.Load()
	if remaining > 0 && tx.fault.remaining.Add(-1) == 0 {
		switch tx.fault.mode.Load() {
		case 1:
			_ = tx.Tx.Rollback()
			return errors.New("synthetic disconnect before commit acknowledgement")
		case 2:
			if err := tx.Tx.Commit(); err != nil {
				return err
			}
			return errors.New("synthetic disconnect after commit")
		}
	}
	return tx.Tx.Commit()
}

var fixtureSequence atomic.Uint64

type sqlFixture struct {
	db              *sql.DB
	store           *SQLStore
	index           *fixtureIndex
	auth            *fixtureAuthorizer
	fault           *commitFault
	scope           Scope
	driverName, dsn string
}

func sqliteOptions() Options {
	opts := enabledOptions()
	opts.SQL.Backend, opts.SQL.Namespace = "sqlite-fixture", "main"
	return opts
}

func newSQLFixture(t *testing.T, kind string) *sqlFixture {
	t.Helper()
	fault := &commitFault{}
	name := fmt.Sprintf("reparse_fixture_%d", fixtureSequence.Add(1))
	sql.Register(name, faultDriver{base: &sqlite3.SQLiteDriver{}, fault: fault})
	path := filepath.Join(t.TempDir(), "synthetic.db")
	dsn := "file:" + filepath.ToSlash(path) + "?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL"
	db, err := sql.Open(name, dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(8)
	t.Cleanup(func() { _ = db.Close() })
	if _, err = db.Exec(syntheticSchema); err != nil {
		t.Fatal(err)
	}
	index := &fixtureIndex{rows: map[string]IndexProbe{}, caps: enabledOptions().Capabilities}
	auth := &fixtureAuthorizer{}
	store, err := NewSQLStore(db, sqliteOptions(), SQLiteFixture, auth, index)
	if err != nil {
		t.Fatal(err)
	}
	scope := Scope{Tenant: 7, KB: "kb", Knowledge: "doc", Kind: kind}
	if err = store.Bootstrap(caller(scope, "system-reconciler"), scope, "old", fixture("old")); err != nil {
		t.Fatal(err)
	}
	index.seed(scope, "old", fixture("old"))
	return &sqlFixture{db: db, store: store, index: index, auth: auth, fault: fault, scope: scope, driverName: name, dsn: dsn}
}

func sqlBegin(t *testing.T, f *sqlFixture, version string) Token {
	t.Helper()
	token, err := f.store.Begin(caller(f.scope, "writer"), f.scope, version, "task-"+version)
	if err != nil {
		t.Fatal(err)
	}
	return token
}
func sqlStage(t *testing.T, f *sqlFixture, token Token) Receipt {
	t.Helper()
	r, err := f.store.Stage(caller(f.scope, "writer"), token, fixture(token.Version))
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func sqlReady(t *testing.T, f *sqlFixture, token Token) {
	t.Helper()
	r := sqlStage(t, f, token)
	f.index.seed(f.scope, token.Version, fixture(token.Version))
	if err := f.store.ConfirmExternal(caller(f.scope, "writer"), token, confirmation(r, true)); err != nil {
		t.Fatal(err)
	}
}
func sqlRead(t *testing.T, f *sqlFixture, version string) {
	t.Helper()
	snapshot, err := f.store.ReadActive(caller(f.scope, "reader"), f.scope, version)
	if err != nil || snapshot.Version != version || !reflect.DeepEqual(snapshot.Outputs, fixture(version)) {
		t.Fatalf("read version %s: rows=%d err=%v", version, len(snapshot.Outputs), err)
	}
}

func TestSQLFileManualFailuresKeepOldVersionAndIndependent300IDs(t *testing.T) {
	for _, kind := range []string{"file", "manual"} {
		for _, phase := range []string{"parse", "sql", "external", "publish"} {
			t.Run(kind+"/"+phase, func(t *testing.T) {
				f := newSQLFixture(t, kind)
				token := sqlBegin(t, f, "new")
				if phase != "parse" {
					if phase == "sql" {
						bad := fixture("new")
						bad[1].ID = bad[0].ID
						if _, err := f.store.Stage(caller(f.scope, "writer"), token, bad); !errors.Is(err, ErrManifest) {
							t.Fatal(err)
						}
					} else {
						r := sqlStage(t, f, token)
						if len(r.IDs) != 300 {
							t.Fatal("not 300 independent IDs")
						}
						if phase == "external" {
							if err := f.store.ConfirmExternal(caller(f.scope, "writer"), token, confirmation(r, true)); !errors.Is(err, ErrIndexMissing) {
								t.Fatal(err)
							}
						}
						if phase == "publish" {
							if err := f.store.Publish(caller(f.scope, "writer"), token); !errors.Is(err, ErrNotReady) {
								t.Fatal(err)
							}
						}
					}
				}
				if err := f.store.Fail(caller(f.scope, "writer"), token); err != nil {
					t.Fatal(err)
				}
				sqlRead(t, f, "old")
				if err := f.store.Publish(caller(f.scope, "writer"), token); !errors.Is(err, ErrStale) {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestSQLPublicationPersistsExactPointerAndReceiptsAcrossStoreReopen(t *testing.T) {
	f := newSQLFixture(t, "file")
	token := sqlBegin(t, f, "new")
	sqlReady(t, f, token)
	if err := f.store.Publish(caller(f.scope, "writer"), token); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open(f.driverName, f.dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	f.db = db
	reopened, err := NewSQLStore(db, sqliteOptions(), SQLiteFixture, f.auth, f.index)
	if err != nil {
		t.Fatal(err)
	}
	f.store = reopened
	sqlRead(t, f, "new")
	if snapshot, err := f.store.ReadActive(caller(f.scope, "reader"), f.scope, "old"); !errors.Is(err, ErrStale) || snapshot.Outputs != nil {
		t.Fatal("old version fallback")
	}
	var old string
	if err := f.db.QueryRow(`SELECT payload FROM rv_versions WHERE tenant_id=7 AND kb_id='kb' AND knowledge_id='doc' AND version_id='old'`).Scan(&old); err != nil {
		t.Fatal(err)
	}
	if old != encode(fixture("old")) {
		t.Fatal("old payload changed")
	}
	var ids, decisions int
	if err := f.db.QueryRow(`SELECT count(*) FROM rv_output_ids`).Scan(&ids); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRow(`SELECT count(*) FROM rv_publications`).Scan(&decisions); err != nil {
		t.Fatal(err)
	}
	if ids != 600 || decisions != 1 {
		t.Fatalf("ids=%d commits=%d", ids, decisions)
	}
}

func TestSQLCommitUncertaintyReconciliationAndRevocation(t *testing.T) {
	for _, mode := range []int64{1, 2} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			f := newSQLFixture(t, "manual")
			token := sqlBegin(t, f, "new")
			sqlReady(t, f, token)
			f.fault.mode.Store(mode)
			f.fault.remaining.Store(2) // claim commits; fault the canonical publication commit
			if err := f.store.Publish(caller(f.scope, "writer"), token); !errors.Is(err, ErrUnknown) {
				t.Fatal(err)
			}
			if _, err := f.store.Begin(caller(f.scope, "writer"), f.scope, "next", "task/next"); !errors.Is(err, ErrUnknown) {
				t.Fatal("unknown admitted next task", err)
			}
			if err := f.store.Publish(caller(f.scope, "writer"), token); !errors.Is(err, ErrUnknown) {
				t.Fatal("unknown was replayed", err)
			}
			if err := f.store.Fail(caller(f.scope, "writer"), token); !errors.Is(err, ErrUnknown) {
				t.Fatal("unknown was failed", err)
			}
			if err := f.store.SetAccess(caller(f.scope, "system-reconciler"), f.scope, false, false); err != nil {
				t.Fatal(err)
			}
			authority := systemAuthority(token)
			authority.Receipt = token.Task
			if _, err := f.store.Reconcile(caller(f.scope, "writer"), token, authority); !errors.Is(err, ErrRevoked) {
				t.Fatal("user reconciled", err)
			}
			decision, err := f.store.Reconcile(caller(f.scope, "system-reconciler"), token, authority)
			if err != nil {
				t.Fatal(err)
			}
			want := Rejected
			version := "old"
			if mode == 2 {
				want = Committed
				version = "new"
			}
			if decision.Outcome != want || !decision.AuthorityChanged || decision.ObservedRead || decision.ObservedWrite {
				t.Fatalf("bad audit %+v", decision)
			}
			if snapshot, err := f.store.ReadActive(caller(f.scope, "reader"), f.scope, version); !errors.Is(err, ErrRevoked) || snapshot.Outputs != nil {
				t.Fatal("reconcile restored read", err)
			}
			if _, err := f.store.Begin(caller(f.scope, "writer"), f.scope, "next", "task/next"); !errors.Is(err, ErrRevoked) {
				t.Fatal("reconcile restored write", err)
			}
			if err := f.store.SetAccess(caller(f.scope, "system-reconciler"), f.scope, true, false); err != nil {
				t.Fatal(err)
			}
			sqlRead(t, f, version)
			repeated, err := f.store.Reconcile(caller(f.scope, "system-reconciler"), token, authority)
			if err != nil || repeated != decision {
				t.Fatal("non-idempotent reconcile", err)
			}
		})
	}
}

func TestSQLConcurrentCASOnlyOnePublicationAndWholeReads(t *testing.T) {
	f := newSQLFixture(t, "file")
	token := sqlBegin(t, f, "new")
	sqlReady(t, f, token)
	const workers = 12
	start := make(chan struct{})
	results := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); <-start; results <- f.store.Publish(caller(f.scope, "writer"), token) }()
	}
	close(start)
	wg.Wait()
	close(results)
	wins := 0
	for err := range results {
		if err == nil {
			wins++
		} else if !errors.Is(err, ErrStale) && !errors.Is(err, ErrUnknown) {
			t.Fatal(err)
		}
	}
	if wins != 1 {
		t.Fatalf("winners=%d", wins)
	}
	sqlRead(t, f, "new")
	var count int
	if err := f.db.QueryRow(`SELECT count(*) FROM rv_publications`).Scan(&count); err != nil || count != 1 {
		t.Fatal("more than one canonical decision", err)
	}
}

func TestSQLRevocationFirstExactScopeAndExternalNoFallback(t *testing.T) {
	f := newSQLFixture(t, "file")
	token := sqlBegin(t, f, "new")
	sqlReady(t, f, token)
	if err := f.store.Publish(caller(f.scope, "writer"), token); err != nil {
		t.Fatal(err)
	}
	foreign := f.scope
	foreign.Tenant++
	if _, err := f.store.ReadActive(caller(f.scope, "reader"), foreign, "new"); !errors.Is(err, ErrRevoked) {
		t.Fatal(err)
	}
	if _, err := f.store.ReadIndexed(caller(f.scope, "reader"), f.scope, "new", physical("old", true)); !errors.Is(err, ErrManifest) {
		t.Fatal(err)
	}
	f.index.mu.Lock()
	delete(f.index.rows, indexKey(f.scope, "new"))
	f.index.mu.Unlock()
	if snapshot, err := f.store.ReadIndexed(caller(f.scope, "reader"), f.scope, "new", physical("new", true)); !errors.Is(err, ErrIndexMissing) || snapshot.Outputs != nil {
		t.Fatal("index fell back", err)
	}
	sqlRead(t, f, "new") // explicit SQL-only read remains a distinct operation
	if err := f.store.SetAccess(caller(f.scope, "system-reconciler"), f.scope, false, false); err != nil {
		t.Fatal(err)
	}
	before := f.index.probes.Load()
	beforeBodies := f.fault.bodyQueries.Load()
	if snapshot, err := f.store.ReadIndexed(caller(f.scope, "reader"), f.scope, "new", physical("new", true)); !errors.Is(err, ErrRevoked) || snapshot.Outputs != nil {
		t.Fatal(err)
	}
	if f.index.probes.Load() != before {
		t.Fatal("revoked read reached external index")
	}
	if f.fault.bodyQueries.Load() != beforeBodies {
		t.Fatal("revoked read loaded a body")
	}
}

func TestSQLDefaultsAndStaleDeliveries(t *testing.T) {
	disabled, err := NewSQLStore(nil, Options{}, SQLiteFixture, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	scope := Scope{Tenant: 7, KB: "kb", Knowledge: "doc", Kind: "file"}
	if _, err = disabled.Begin(context.Background(), scope, "new", "task"); !errors.Is(err, ErrDisabled) {
		t.Fatal(err)
	}
	if _, err = disabled.ReadActive(context.Background(), scope, "old"); !errors.Is(err, ErrDisabled) {
		t.Fatal(err)
	}
	f := newSQLFixture(t, "file")
	old := sqlBegin(t, f, "first")
	next := sqlBegin(t, f, "next")
	if _, err = f.store.Stage(caller(f.scope, "writer"), old, fixture("first")); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	if _, err = f.store.Begin(caller(f.scope, "writer"), f.scope, "other", next.Task); !errors.Is(err, ErrStale) {
		t.Fatal("task reused", err)
	}
	if err = f.store.SetAccess(caller(f.scope, "system-reconciler"), f.scope, true, true); err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.Stage(caller(f.scope, "writer"), next, fixture("next")); !errors.Is(err, ErrRevoked) {
		t.Fatal("same bits did not advance epoch", err)
	}
	personal := f.scope
	personal.PersonalManaged = true
	if _, err = f.store.Begin(caller(personal, "writer"), personal, "new", "new"); !errors.Is(err, ErrScope) {
		t.Fatal(err)
	}
}

func TestSQLCandidateAndStoredBodyCorruptionFailClosed(t *testing.T) {
	f := newSQLFixture(t, "manual")
	token := sqlBegin(t, f, "new")
	r := sqlStage(t, f, token)
	f.index.seed(f.scope, token.Version, fixture(token.Version))
	wrong := confirmation(r, true)
	wrong.Target.Dimension++
	if err := f.store.ConfirmExternal(caller(f.scope, "writer"), token, wrong); !errors.Is(err, ErrManifest) {
		t.Fatal(err)
	}
	if _, err := f.store.Stage(caller(f.scope, "writer"), token, fixture("new")); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`UPDATE rv_versions SET payload=? WHERE version_id='old'`, strings.Replace(encode(fixture("old")), "synthetic block 0", "changed", 1)); err != nil {
		t.Fatal(err)
	}
	if snapshot, err := f.store.ReadActive(caller(f.scope, "reader"), f.scope, "old"); !errors.Is(err, ErrManifest) || snapshot.Outputs != nil {
		t.Fatal("corrupt payload readable", err)
	}
}

func TestSQLCanonicalDecisionNeverRollsBackANewerVersion(t *testing.T) {
	f := newSQLFixture(t, "file")
	first := sqlBegin(t, f, "first")
	sqlReady(t, f, first)
	if err := f.store.Publish(caller(f.scope, "writer"), first); err != nil {
		t.Fatal(err)
	}
	next := sqlBegin(t, f, "next")
	sqlReady(t, f, next)
	if err := f.store.Publish(caller(f.scope, "writer"), next); err != nil {
		t.Fatal(err)
	}
	authority := systemAuthority(first)
	authority.Receipt = first.Task
	decision, err := f.store.Reconcile(caller(f.scope, "system-reconciler"), first, authority)
	if err != nil || decision.Outcome != Committed {
		t.Fatal(err)
	}
	sqlRead(t, f, "next")
}

func TestSQLReconciliationFencesPublisherThatHasNotTakenTheRowLock(t *testing.T) {
	f := newSQLFixture(t, "manual")
	token := sqlBegin(t, f, "new")
	sqlReady(t, f, token)
	f.auth.blocked, f.auth.release = make(chan struct{}), make(chan struct{})
	f.auth.writeCalls.Store(0)
	f.auth.blockWriteCall.Store(3)
	result := make(chan error, 1)
	go func() { result <- f.store.Publish(caller(f.scope, "writer"), token) }()
	<-f.auth.blocked // durable claim exists, canonical transaction has not acquired its row lock
	authority := systemAuthority(token)
	authority.Receipt = token.Task
	decision, err := f.store.Reconcile(caller(f.scope, "system-reconciler"), token, authority)
	close(f.auth.release)
	if err != nil || decision.Outcome != Rejected {
		t.Fatal("system could not fence delayed publisher", err)
	}
	if err := <-result; !errors.Is(err, ErrStale) {
		t.Fatal("late publisher was not fenced", err)
	}
	sqlRead(t, f, "old")
}

func TestSQLIndexDisappearsAfterReadinessAndRevocationHasPriority(t *testing.T) {
	f := newSQLFixture(t, "file")
	token := sqlBegin(t, f, "new")
	sqlReady(t, f, token)
	f.index.mu.Lock()
	delete(f.index.rows, indexKey(f.scope, "new"))
	f.index.mu.Unlock()
	if err := f.store.Publish(caller(f.scope, "writer"), token); !errors.Is(err, ErrIndexMissing) {
		t.Fatal(err)
	}
	sqlRead(t, f, "old")
	if err := f.store.Publish(caller(f.scope, "writer"), token); !errors.Is(err, ErrUnknown) {
		t.Fatal("claimed operation replayed", err)
	}
	authority := systemAuthority(token)
	authority.Receipt = token.Task
	if d, err := f.store.Reconcile(caller(f.scope, "system-reconciler"), token, authority); err != nil || d.Outcome != Rejected {
		t.Fatal(err)
	}
	f.index.mu.Lock()
	f.index.caps = IndexCapabilities{}
	f.index.mu.Unlock()
	if err := f.store.SetAccess(caller(f.scope, "system-reconciler"), f.scope, false, false); err != nil {
		t.Fatal("index outage blocked revocation", err)
	}
	if _, err := f.store.Begin(caller(f.scope, "writer"), f.scope, "next", "task/next"); !errors.Is(err, ErrRevoked) {
		t.Fatal("capability failure hid revocation", err)
	}
}

func TestSQLScopeIsolationAndGlobalPhysicalVersionIdentity(t *testing.T) {
	f := newSQLFixture(t, "file")
	foreign := f.scope
	foreign.Tenant++
	if err := f.store.Bootstrap(caller(foreign, "system-reconciler"), foreign, "foreign-old", fixture("foreign-old")); err != nil {
		t.Fatal(err)
	}
	if snapshot, err := f.store.ReadActive(caller(foreign, "reader"), foreign, "foreign-old"); err != nil || !reflect.DeepEqual(snapshot.Outputs, fixture("foreign-old")) {
		t.Fatal(err)
	}
	if _, err := f.store.ReadActive(caller(f.scope, "reader"), foreign, "foreign-old"); !errors.Is(err, ErrRevoked) {
		t.Fatal(err)
	}
	token := sqlBegin(t, f, "reserved-global-version")
	if _, err := f.store.Begin(caller(foreign, "writer"), foreign, token.Version, "foreign-task"); !errors.Is(err, ErrStale) {
		t.Fatal("physical version namespace collision admitted", err)
	}
	sqlRead(t, f, "old")
}

func TestSQLReadersCrossAtomicPublicationAndRetainWholeSnapshots(t *testing.T) {
	f := newSQLFixture(t, "file")
	token := sqlBegin(t, f, "new")
	sqlReady(t, f, token)
	before := make(chan struct{}, 8)
	after := make(chan struct{})
	failures := make(chan error, 16)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			old, err := f.store.ReadActive(caller(f.scope, "reader"), f.scope, "old")
			if err != nil || !reflect.DeepEqual(old.Outputs, fixture("old")) {
				failures <- fmt.Errorf("old snapshot %v", err)
			}
			before <- struct{}{}
			<-after
			fresh, err := f.store.ReadActive(caller(f.scope, "reader"), f.scope, "new")
			if err != nil || !reflect.DeepEqual(fresh.Outputs, fixture("new")) {
				failures <- fmt.Errorf("new snapshot %v", err)
			}
		}()
	}
	for i := 0; i < 8; i++ {
		<-before
	}
	err := f.store.Publish(caller(f.scope, "writer"), token)
	close(after)
	if err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	close(failures)
	for err := range failures {
		t.Error(err)
	}
}

func TestSQLMetadataPinsReadsAndNeverLoadsCandidateBodies(t *testing.T) {
	f := newSQLFixture(t, "manual")
	before := f.fault.bodyQueries.Load()
	metadata, err := f.store.Metadata(caller(f.scope, "reader"), f.scope)
	if err != nil || metadata.ActiveVersion != "old" || metadata.Revision != 1 || f.fault.bodyQueries.Load() != before {
		t.Fatal("metadata loaded a body", err)
	}
	token := sqlBegin(t, f, "new")
	sqlReady(t, f, token)
	if err := f.store.Publish(caller(f.scope, "writer"), token); err != nil {
		t.Fatal(err)
	}
	before = f.fault.bodyQueries.Load()
	if _, err := f.store.ReadActive(caller(f.scope, "reader"), f.scope, metadata.ActiveVersion); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	if f.fault.bodyQueries.Load() != before {
		t.Fatal("stale metadata read old body")
	}
	if err := f.store.SetAccess(caller(f.scope, "system-reconciler"), f.scope, false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Metadata(caller(f.scope, "reader"), f.scope); !errors.Is(err, ErrRevoked) {
		t.Fatal(err)
	}
	if f.fault.bodyQueries.Load() != before {
		t.Fatal("revoked metadata loaded body")
	}
}

func TestSQLPhysicalSchemaAndAuthorizerAreRequired(t *testing.T) {
	f := newSQLFixture(t, "file")
	for _, bad := range []Options{enabledOptions(), func() Options { o := sqliteOptions(); o.SQL.Namespace = "temp"; return o }()} {
		if _, err := NewSQLStore(f.db, bad, SQLiteFixture, f.auth, f.index); !errors.Is(err, ErrCapability) {
			t.Fatal("unbound fixture schema", err)
		}
	}
	opts := enabledOptions()
	opts.SQL.Namespace = `bad".schema`
	if _, err := NewSQLStore(f.db, opts, PostgreSQL, f.auth, f.index); !errors.Is(err, ErrCapability) {
		t.Fatal(err)
	}
	if _, err := NewSQLStore(f.db, sqliteOptions(), SQLiteFixture, nil, f.index); !errors.Is(err, ErrCapability) {
		t.Fatal(err)
	}
	if _, err := f.store.Metadata(context.Background(), f.scope); !errors.Is(err, ErrRevoked) {
		t.Fatal(err)
	}
}

func TestSQLAuthorizerIdentityCannotChangeAfterDocumentLock(t *testing.T) {
	f := newSQLFixture(t, "file")
	var calls atomic.Int64
	changing := authorizerFunc(func(context.Context, *sql.Tx, Scope, Permission) (string, error) {
		if calls.Add(1) == 1 {
			return "first-principal", nil
		}
		return "different-principal", nil
	})
	store, err := NewSQLStore(f.db, sqliteOptions(), SQLiteFixture, changing, f.index)
	if err != nil {
		t.Fatal(err)
	}
	before := f.fault.bodyQueries.Load()
	if snapshot, err := store.ReadActive(context.Background(), f.scope, "old"); !errors.Is(err, ErrRevoked) || snapshot.Outputs != nil {
		t.Fatal("identity drift accepted", err)
	}
	if f.fault.bodyQueries.Load() != before {
		t.Fatal("identity drift loaded body")
	}
}
