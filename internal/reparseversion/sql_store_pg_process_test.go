//go:build reparseversion_postgres

package reparseversion

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// Each worker independently opens the controlled synthetic primary and uses
// its own SQLStore, authorizer and index. No process-local mutex is shared.
func TestPGCrossProcessCAS(t *testing.T) {
	if os.Getenv("REPARSEVERSION_PG_CHILD") == "1" {
		runPGChild(t)
		return
	}
	f := newPGFixture(t)
	directory := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	children := make([]*exec.Cmd, 0, 2)
	outputs := make([]*bytes.Buffer, 0, 2)
	// Always reap children, including setup/barrier failures.
	t.Cleanup(func() {
		cancel()
		for _, child := range children {
			if child.ProcessState == nil {
				_ = child.Wait()
			}
		}
	})
	for _, name := range []string{"a", "b"} {
		command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPGCrossProcessCAS$", "-test.v")
		output := &bytes.Buffer{}
		command.Stdout, command.Stderr = output, output
		command.Env = append(os.Environ(), "REPARSEVERSION_PG_CHILD=1", "REPARSEVERSION_PG_CHILD_NAME="+name, "REPARSEVERSION_PG_CHILD_SCHEMA="+f.store.opts.SQL.Namespace, "REPARSEVERSION_PG_CHILD_DIRECTORY="+directory)
		if err := command.Start(); err != nil {
			t.Fatal("cannot start synthetic child")
		}
		children = append(children, command)
		outputs = append(outputs, output)
	}
	for _, name := range []string{"a", "b"} {
		waitPGFile(t, ctx, filepath.Join(directory, name+".ready"))
	}
	if err := os.WriteFile(filepath.Join(directory, "release"), []byte("release"), 0600); err != nil {
		t.Fatal(err)
	}
	for i, child := range children {
		if err := child.Wait(); err != nil {
			t.Fatalf("synthetic child failed or raced: %s", outputs[i].String())
		}
		if !strings.Contains(outputs[i].String(), "--- PASS: TestPGCrossProcessCAS") {
			t.Fatal("child selected no passing test")
		}
	}
	wins := 0
	for _, name := range []string{"a", "b"} {
		data, err := os.ReadFile(filepath.Join(directory, name+".result"))
		if err != nil {
			t.Fatal(err)
		}
		if string(data) == "winner" {
			wins++
		} else if string(data) != "superseded" {
			t.Fatal("invalid worker decision")
		}
	}
	if wins != 1 {
		t.Fatalf("cross-process winners=%d", wins)
	}
	var publications int
	if err := f.db.QueryRow(`SELECT count(*) FROM ` + pgx.Identifier{f.store.opts.SQL.Namespace, "rv_publications"}.Sanitize()).Scan(&publications); err != nil || publications != 1 {
		t.Fatal("canonical receipt count", publications, err)
	}
	metadata, err := f.store.Metadata(caller(f.scope, "reader"), f.scope)
	if err != nil {
		t.Fatal(err)
	}
	sqlRead(t, f, metadata.ActiveVersion)
	t.Log("two independent processes; one generation/CAS winner and one publication receipt; children exited zero")
}

func waitPGFile(t *testing.T, ctx context.Context, path string) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("synthetic worker barrier timed out")
		case <-ticker.C:
		}
	}
}

func runPGChild(t *testing.T) {
	if os.Getenv("REPARSEVERSION_PG_SYNTHETIC_ONLY") != "1" {
		t.Fatal("synthetic authorization required")
	}
	settings := syntheticPGSettings{Port: os.Getenv("REPARSEVERSION_TEST_POSTGRES_PORT"), Password: os.Getenv("REPARSEVERSION_TEST_POSTGRES_PASSWORD"), LegacyDSN: os.Getenv("REPARSEVERSION_TEST_POSTGRES_DSN")}
	config, err := syntheticPGConfig(settings)
	if err != nil {
		t.Fatal("child effective target rejected")
	}
	schema := os.Getenv("REPARSEVERSION_PG_CHILD_SCHEMA")
	if !storeSchema.MatchString(schema) || !strings.HasPrefix(schema, "rv_test_") {
		t.Fatal("child schema rejected")
	}
	config.RuntimeParams["search_path"] = pgx.Identifier{schema}.Sanitize() + ",pg_catalog"
	db := stdlib.OpenDB(*config)
	defer db.Close()
	opts := enabledOptions()
	opts.SQL.Namespace = schema
	index := &fixtureIndex{rows: map[string]IndexProbe{}, caps: opts.Capabilities}
	auth := &fixtureAuthorizer{}
	store, err := NewSQLStore(db, opts, PostgreSQL, auth, index)
	if err != nil {
		t.Fatal(err)
	}
	scope := Scope{Tenant: 7, KB: "kb", Knowledge: "doc", Kind: "file"}
	f := &sqlFixture{db: db, store: store, index: index, auth: auth, scope: scope}
	name := os.Getenv("REPARSEVERSION_PG_CHILD_NAME")
	if name != "a" && name != "b" {
		t.Fatal("child identity rejected")
	}
	directory := os.Getenv("REPARSEVERSION_PG_CHILD_DIRECTORY")
	version := "candidate_" + name
	token := sqlBegin(t, f, version)
	if err := os.WriteFile(filepath.Join(directory, name+".ready"), []byte("ready"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	waitPGFile(t, ctx, filepath.Join(directory, "release"))
	result := "superseded"
	receipt, err := store.Stage(caller(scope, "writer"), token, fixture(version))
	if err == nil {
		index.seed(scope, version, fixture(version))
		err = store.ConfirmExternal(caller(scope, "writer"), token, confirmation(receipt, true))
		if err == nil {
			err = store.Publish(caller(scope, "writer"), token)
			if err == nil {
				result = "winner"
			}
		}
	}
	if err != nil && !errors.Is(err, ErrStale) && !errors.Is(err, ErrUnknown) {
		t.Fatal("unexpected cross-process storage error")
	}
	if err := os.WriteFile(filepath.Join(directory, name+".result"), []byte(result), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestPGClaimUnknownRequiresReconcile(t *testing.T) {
	for _, mode := range []int64{1, 2} {
		t.Run(string(rune('0'+mode)), func(t *testing.T) {
			f := newPGFixture(t)
			token := sqlBegin(t, f, "new")
			sqlReady(t, f, token)
			f.fault.mode.Store(mode)
			f.fault.remaining.Store(1)
			if err := f.store.Publish(caller(f.scope, "writer"), token); !errors.Is(err, ErrUnknown) {
				t.Fatal(err)
			}
			if err := f.store.Publish(caller(f.scope, "writer"), token); !errors.Is(err, ErrUnknown) {
				t.Fatal("blind retry", err)
			}
			if err := f.store.SetAccess(caller(f.scope, "system-reconciler"), f.scope, false, false); err != nil {
				t.Fatal(err)
			}
			authority := systemAuthority(token)
			authority.Receipt = token.Task
			decision, err := f.store.Reconcile(caller(f.scope, "system-reconciler"), token, authority)
			if err != nil || decision.Outcome != Rejected || decision.ObservedRead || decision.ObservedWrite {
				t.Fatal("claim reconcile violated revocation")
			}
		})
	}
}

func TestPGRollbackUnknownRequiresReconcile(t *testing.T) {
	f := newPGFixture(t)
	token := sqlBegin(t, f, "new")
	sqlReady(t, f, token)
	f.index.mu.Lock()
	delete(f.index.rows, indexKey(f.scope, "new"))
	f.index.mu.Unlock()
	f.fault.rollbackFault.Store(true)
	if err := f.store.Publish(caller(f.scope, "writer"), token); !errors.Is(err, ErrUnknown) {
		t.Fatal("rollback outcome lost", err)
	}
	if err := f.store.Publish(caller(f.scope, "writer"), token); !errors.Is(err, ErrUnknown) {
		t.Fatal("rollback blindly retried", err)
	}
	authority := systemAuthority(token)
	authority.Receipt = token.Task
	if result, err := f.store.Reconcile(caller(f.scope, "system-reconciler"), token, authority); err != nil || result.Outcome != Rejected {
		t.Fatal("rollback reconcile failed")
	}
	sqlRead(t, f, "old")
}
