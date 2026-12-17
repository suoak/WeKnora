package access_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	sqliteDriver "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// Test-only delegating connector over the actual SQLite driver. No registration
// replacement, production injection API, policy substitute or fake successful
// Rows; only acquisition/Begin/completion boundaries are counted/paused.
type k1AcquisitionCounts struct {
	connects, begins, commits, rollbacks, closes atomic.Int32
	beforeBegin                                  func()
}

var (
	_ driver.ConnBeginTx    = (*sqliteDriver.SQLiteConn)(nil)
	_ driver.QueryerContext = (*sqliteDriver.SQLiteConn)(nil)
	_ driver.ExecerContext  = (*sqliteDriver.SQLiteConn)(nil)
)

type k1CountingConnector struct {
	dsn    string
	counts *k1AcquisitionCounts
}

func (c k1CountingConnector) Driver() driver.Driver { return &sqliteDriver.SQLiteDriver{} }
func (c k1CountingConnector) Connect(context.Context) (driver.Conn, error) {
	c.counts.connects.Add(1)
	conn, err := (&sqliteDriver.SQLiteDriver{}).Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &k1CountingConn{conn, c.counts}, nil
}

type k1CountingConn struct {
	driver.Conn
	counts *k1AcquisitionCounts
}

func (c *k1CountingConn) Close() error { c.counts.closes.Add(1); return c.Conn.Close() }
func (c *k1CountingConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}

func (c *k1CountingConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
}

func (c *k1CountingConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.counts.begins.Add(1)
	if c.counts.beforeBegin != nil {
		c.counts.beforeBegin()
	}
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &k1CountingTx{tx, c.counts}, nil
}

type k1CountingTx struct {
	driver.Tx
	counts *k1AcquisitionCounts
}

func (tx *k1CountingTx) Commit() error   { tx.counts.commits.Add(1); return tx.Tx.Commit() }
func (tx *k1CountingTx) Rollback() error { tx.counts.rollbacks.Add(1); return tx.Tx.Rollback() }

func k1CountedRoot(t *testing.T) (*gorm.DB, context.Context, interfaces.KnowledgeBaseService, *k1AcquisitionCounts, *sql.DB) {
	t.Helper()
	base, ctx, _ := k1NativeFixture(t)
	counts := &k1AcquisitionCounts{}
	pool := sql.OpenDB(k1CountingConnector{base.Dialector.(*sqlite.Dialector).DSN, counts})
	pool.SetMaxOpenConns(1)
	pool.SetMaxIdleConns(0) // no cached Conn may hide a fresh acquisition
	t.Cleanup(func() { _ = pool.Close() })
	root := base.Session(&gorm.Session{NewDB: true, Initialized: true})
	root.Config.ConnPool, root.Statement.ConnPool = pool, pool
	root.Statement.DB = root
	repo := repository.NewKnowledgeBaseRepository(root) // normal bootstrap before measurement
	kbs := service.NewKnowledgeBaseService(repo, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	require.Zero(t, pool.Stats().Idle)
	counts.connects.Store(0)
	counts.begins.Store(0)
	counts.closes.Store(0)
	return root, ctx, kbs, counts, pool
}

func TestNativeWikiK1SameConfigPreflightBeforeConnectAndBegin(t *testing.T) {
	for _, mode := range []string{"control", "prepare", "dry_run", "query_fields", "skip_hooks", "root_error", "root_context_error", "inventory_drift"} {
		t.Run(mode, func(t *testing.T) {
			root, ctx, kbs, counts, pool := k1CountedRoot(t)
			config := root.Config
			cause := errors.New("original preflight root error")
			switch mode {
			case "prepare":
				root.Config.PrepareStmt = true
			case "dry_run":
				root.Config.DryRun = true
			case "query_fields":
				root.Config.QueryFields = true
			case "skip_hooks":
				root.Statement.SkipHooks = true
			case "root_error":
				root.Error = cause
			case "root_context_error":
				c, cancel := context.WithCancel(context.Background())
				cancel()
				root.Statement.Context = c
			case "inventory_drift":
				root.Plugins["knowhub.private_kb_guard"] = root.Plugins["knowhub.asset_lifecycle_read"]
			}
			require.Same(t, config, root.Config, "direct mutation, never Session-created foreign Config/pool")
			h, err := access.NewNativeWikiK1ForTest(root, ctx, kbs)
			if mode == "control" {
				require.NoError(t, err)
				require.NotNil(t, h)
				require.NotNil(t, h.Read())
				require.NoError(t, h.Activate())
				require.EqualValues(t, 1, counts.connects.Load())
				require.EqualValues(t, 1, counts.begins.Load())
				require.NoError(t, h.Close(true, nil))
				require.EqualValues(t, 1, counts.commits.Load())
			} else {
				require.Error(t, err)
				require.Nil(t, h)
				require.Zero(t, counts.connects.Load())
				require.Zero(t, counts.begins.Load())
				require.Zero(t, counts.commits.Load())
				require.Zero(t, counts.rollbacks.Load())
				if mode == "root_error" {
					require.ErrorIs(t, err, cause)
				}
				if mode == "root_context_error" {
					require.ErrorIs(t, err, context.Canceled)
				}
			}
			require.Zero(t, pool.Stats().InUse)
		})
	}
}

func TestNativeWikiK1PostOwnerErrorHandleIsCleanupOnly(t *testing.T) {
	root, ctx, kbs, counts, pool := k1CountedRoot(t)
	// Test-only native driver edge: synchronizes mutation before worker ready,
	// AFTER pure validation, to exercise genuine post-owner Attach refusal.
	counts.beforeBegin = func() { root.Config.DryRun = true }
	h, err := access.NewNativeWikiK1ForTest(root, ctx, kbs)
	require.Error(t, err)
	require.NotNil(t, h)
	require.Nil(t, h.Read())
	require.Error(t, h.Activate())
	select {
	case <-h.CleanupDone():
	case <-time.After(time.Second):
		t.Fatal("post-owner cleanup not confirmed")
	}
	require.EqualValues(t, 1, counts.connects.Load())
	require.EqualValues(t, 1, counts.begins.Load())
	require.EqualValues(t, 1, counts.rollbacks.Load())
	require.Zero(t, counts.commits.Load())
	require.Error(t, h.Close(true, err))
	require.Error(t, h.Activate())
	root.Config.DryRun = false
	require.NoError(t, pool.Ping(), "cleanup did not close shared root pool")
}

func TestNativeWikiK1LateBeginQuarantineHasNoFacadeOrActivation(t *testing.T) {
	root, ctx, kbs, counts, pool := k1CountedRoot(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	counts.beforeBegin = func() { close(entered); <-release }
	type outcome struct {
		h   *access.NativeWikiK1ForTest
		err error
	}
	returned := make(chan outcome, 1)
	go func() {
		h, err := access.NewNativeWikiK1LimitsForTest(root, ctx, kbs, 100*time.Millisecond, 30*time.Millisecond)
		returned <- outcome{h, err}
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("real Begin not entered")
	}
	var out outcome
	select {
	case out = <-returned:
	case <-time.After(time.Second):
		t.Fatal("constructor did not return bounded quarantine")
	}
	require.ErrorIs(t, out.err, access.ErrNativeWikiNamespaceReleaseUnconfirmed)
	require.NotNil(t, out.h)
	require.Nil(t, out.h.Read())
	require.Error(t, out.h.Activate())
	require.Zero(t, counts.rollbacks.Load())
	require.Zero(t, counts.commits.Load())
	require.Zero(t, counts.closes.Load())
	require.ErrorIs(t, out.h.Close(true, nil), access.ErrNativeWikiNamespaceReleaseUnconfirmed)
	unblock()
	select {
	case <-out.h.CleanupDone():
	case <-time.After(time.Second):
		t.Fatal("late Begin resources not cleaned")
	}
	require.EqualValues(t, 1, counts.begins.Load())
	require.EqualValues(t, 1, counts.rollbacks.Load())
	require.Zero(t, counts.commits.Load())
	require.Error(t, out.h.Activate())
	require.Nil(t, out.h.Read())
	require.ErrorIs(t, out.h.Close(true, nil), access.ErrNativeWikiNamespaceReleaseUnconfirmed)
	require.NoError(t, pool.Ping())
}
