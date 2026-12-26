//go:build reparseversion_postgres

package reparseversion

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

func newPGFixture(t *testing.T) *sqlFixture {
	t.Helper()
	// This build tag is opt-in. Missing authorization fails rather than skips;
	// the prepared workflow supplies a disposable loopback-only service DB.
	if os.Getenv("REPARSEVERSION_PG_SYNTHETIC_ONLY") != "1" {
		t.Fatal("synthetic-only PostgreSQL opt-in required")
	}
	settings := syntheticPGSettings{Port: os.Getenv("REPARSEVERSION_TEST_POSTGRES_PORT"), Password: os.Getenv("REPARSEVERSION_TEST_POSTGRES_PASSWORD"), LegacyDSN: os.Getenv("REPARSEVERSION_TEST_POSTGRES_DSN")}
	config, err := syntheticPGConfig(settings)
	if err != nil {
		t.Fatal("invalid synthetic database configuration")
	}
	base, err := openSyntheticPG(settings, func(c *pgx.ConnConfig) *sql.DB { return stdlib.OpenDB(*c) })
	if err != nil {
		t.Fatal("synthetic connection fields rejected before open")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var database string
	if err = base.QueryRowContext(ctx, "SELECT current_database()").Scan(&database); err != nil || database != "reparseversion_synthetic" {
		_ = base.Close()
		t.Fatal("synthetic primary is unavailable")
	}
	random := make([]byte, 8)
	if _, err = rand.Read(random); err != nil {
		t.Fatal(err)
	}
	schema := "rv_test_" + hex.EncodeToString(random)
	identifier := pgx.Identifier{schema}.Sanitize()
	if _, err = base.ExecContext(ctx, "CREATE SCHEMA "+identifier); err != nil {
		_ = base.Close()
		t.Fatal("cannot create synthetic schema")
	}
	config = config.Copy()
	config.RuntimeParams["search_path"] = identifier + ",pg_catalog"
	registered := stdlib.RegisterConnConfig(config)
	fault := &commitFault{}
	name := fmt.Sprintf("reparse_pg_fixture_%d", fixtureSequence.Add(1))
	sql.Register(name, faultDriver{base: stdlib.GetDefaultDriver(), fault: fault})
	db, err := sql.Open(name, registered)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(8)
	t.Cleanup(func() {
		_ = db.Close()
		stdlib.UnregisterConnConfig(registered)
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = base.ExecContext(cleanup, "DROP SCHEMA "+identifier+" CASCADE")
		_ = base.Close()
	})
	for _, statement := range strings.Split(syntheticSchema, ";") {
		if strings.TrimSpace(statement) != "" {
			if _, err = db.ExecContext(ctx, statement); err != nil {
				t.Fatal("synthetic schema setup failed")
			}
		}
	}
	opts := enabledOptions()
	opts.SQL.Namespace = schema
	index := &fixtureIndex{rows: map[string]IndexProbe{}, caps: opts.Capabilities}
	auth := &fixtureAuthorizer{}
	store, err := NewSQLStore(db, opts, PostgreSQL, auth, index)
	if err != nil {
		t.Fatal(err)
	}
	scope := Scope{Tenant: 7, KB: "kb", Knowledge: "doc", Kind: "file"}
	if err = store.Bootstrap(caller(scope, "system-reconciler"), scope, "old", fixture("old")); err != nil {
		t.Fatal(err)
	}
	index.seed(scope, "old", fixture("old"))
	return &sqlFixture{db: db, store: store, index: index, auth: auth, fault: fault, scope: scope, driverName: name, dsn: registered}
}

func TestPGExactVersionPublicationAndConcurrentCAS(t *testing.T) {
	f := newPGFixture(t)
	token := sqlBegin(t, f, "new")
	sqlReady(t, f, token)
	results := make(chan error, 8)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); results <- f.store.Publish(caller(f.scope, "writer"), token) }()
	}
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
		t.Fatalf("CAS winners=%d", wins)
	}
	sqlRead(t, f, "new")
	if snapshot, err := f.store.ReadActive(caller(f.scope, "reader"), f.scope, "old"); !errors.Is(err, ErrStale) || snapshot.Outputs != nil {
		t.Fatal("old fallback", err)
	}
}

func TestPGCommitFaultRecoveryDoesNotRestoreRevokedAccess(t *testing.T) {
	for _, mode := range []int64{1, 2} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			f := newPGFixture(t)
			token := sqlBegin(t, f, "new")
			sqlReady(t, f, token)
			f.fault.mode.Store(mode)
			f.fault.remaining.Store(2)
			if err := f.store.Publish(caller(f.scope, "writer"), token); !errors.Is(err, ErrUnknown) {
				t.Fatal(err)
			}
			if err := f.store.SetAccess(caller(f.scope, "system-reconciler"), f.scope, false, false); err != nil {
				t.Fatal(err)
			}
			authority := systemAuthority(token)
			authority.Receipt = token.Task
			decision, err := f.store.Reconcile(caller(f.scope, "system-reconciler"), token, authority)
			if err != nil {
				t.Fatal(err)
			}
			want := Rejected
			if mode == 2 {
				want = Committed
			}
			if decision.Outcome != want || decision.ObservedRead || decision.ObservedWrite || !decision.AuthorityChanged {
				t.Fatal("wrong audit decision")
			}
			if _, err := f.store.ReadActive(caller(f.scope, "reader"), f.scope, "old"); !errors.Is(err, ErrRevoked) {
				t.Fatal("access restored", err)
			}
		})
	}
}

func TestPGMissingExternalIndexNeverFallsBack(t *testing.T) {
	f := newPGFixture(t)
	token := sqlBegin(t, f, "new")
	sqlReady(t, f, token)
	if err := f.store.Publish(caller(f.scope, "writer"), token); err != nil {
		t.Fatal(err)
	}
	f.index.mu.Lock()
	delete(f.index.rows, indexKey(f.scope, "new"))
	f.index.mu.Unlock()
	if snapshot, err := f.store.ReadIndexed(caller(f.scope, "reader"), f.scope, "new", physical("new", true)); !errors.Is(err, ErrIndexMissing) || snapshot.Outputs != nil {
		t.Fatal("index fallback", err)
	}
}

func TestPGRetainedVersionAuthorizationAndDeadline(t *testing.T) {
	f := newPGFixture(t)
	token := sqlBegin(t, f, "new")
	sqlReady(t, f, token)
	if err := f.store.Publish(caller(f.scope, "writer"), token); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetRetention(caller(f.scope, "system-reconciler"), f.scope, "old", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got, err := f.store.ReadRetained(caller(f.scope, "reader"), f.scope, "old"); err != nil || got.Version != "old" || len(got.Outputs) != 300 {
		t.Fatal("PG retained read", err)
	}
	if err := f.store.SetRetention(caller(f.scope, "system-reconciler"), f.scope, "old", time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if got, err := f.store.ReadRetained(caller(f.scope, "reader"), f.scope, "old"); !errors.Is(err, ErrRetention) || got.Outputs != nil {
		t.Fatal("expired PG retained read", err)
	}
	if err := f.store.SetAccess(caller(f.scope, "system-reconciler"), f.scope, false, false); err != nil {
		t.Fatal(err)
	}
	if got, err := f.store.ReadRetained(caller(f.scope, "reader"), f.scope, "old"); !errors.Is(err, ErrRevoked) || got.Outputs != nil {
		t.Fatal("PG retention restored access", err)
	}
}
