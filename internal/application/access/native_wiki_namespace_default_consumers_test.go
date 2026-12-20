package access_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// TEST ONLY: delegates to the actual SQLite driver and genuine sql.Rows. No
// fake successful row, schema substitute, callback or connector enters N APIs.
type n1DriverBarrier struct {
	counts                 k1AcquisitionCounts
	armed                  atomic.Bool
	pauseNext, pauseReturn bool
	entered, release       chan struct{}
	once                   sync.Once
	queries, rowCloses     atomic.Int32
}
type n1BarrierConnector struct {
	k1CountingConnector
	barrier *n1DriverBarrier
}

func (c n1BarrierConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.k1CountingConnector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &n1BarrierConn{conn, c.barrier}, nil
}

type n1BarrierConn struct {
	driver.Conn
	barrier *n1DriverBarrier
}

func (c *n1BarrierConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}

func (c *n1BarrierConn) ExecContext(ctx context.Context, q string, a []driver.NamedValue) (driver.Result, error) {
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, a)
}

func (c *n1BarrierConn) QueryContext(ctx context.Context, q string, a []driver.NamedValue) (driver.Rows, error) {
	c.barrier.queries.Add(1)
	rows, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, q, a)
	if err != nil {
		return nil, err
	}
	outer := c.barrier.armed.Load() && strings.HasPrefix(q, "SELECT * FROM `knowledges`")
	if outer && c.barrier.pauseReturn {
		c.barrier.once.Do(func() { close(c.barrier.entered); <-c.barrier.release })
	}
	return &n1BarrierRows{Rows: rows, barrier: c.barrier, pause: outer && c.barrier.pauseNext}, nil
}

type n1BarrierRows struct {
	driver.Rows
	barrier *n1DriverBarrier
	pause   bool
}

func (r *n1BarrierRows) Next(values []driver.Value) error {
	if r.pause {
		r.barrier.once.Do(func() { close(r.barrier.entered); <-r.barrier.release })
	}
	return r.Rows.Next(values)
}
func (r *n1BarrierRows) Close() error { r.barrier.rowCloses.Add(1); return r.Rows.Close() }
func n1BarrierFixture(t *testing.T, b *n1DriverBarrier) (*n1RealFixture, *sql.DB) {
	t.Helper()
	f := documentaccess.NewFromMigratedTemplate(t)
	pool := sql.OpenDB(n1BarrierConnector{k1CountingConnector{f.DB.Dialector.(*sqlite.Dialector).DSN, &b.counts}, b})
	pool.SetMaxOpenConns(1)
	pool.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	root := f.DB.Session(&gorm.Session{NewDB: true, Initialized: true})
	root.Config.ConnPool = pool
	root.Statement.ConnPool = pool
	root.Statement.DB = root
	return n1RealOnDB(t, true, root), pool
}

func waitN1Signal(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(8 * time.Second):
		t.Fatal("bounded N1 barrier timeout")
	}
}

func TestNativeWikiN1LiveRowsAndLateRowsQuarantine(t *testing.T) {
	for _, mode := range []string{"consumer_next", "late_driver_return"} {
		t.Run(mode, func(t *testing.T) {
			b := &n1DriverBarrier{pauseNext: mode == "consumer_next", pauseReturn: mode == "late_driver_return", entered: make(chan struct{}), release: make(chan struct{})}
			f, pool := n1BarrierFixture(t, b)
			h, err := access.NewNativeWikiN1ForTest(f.db, f.ctx, "public-kb", []string{"public-doc"})
			require.NoError(t, err)
			t.Cleanup(func() { _ = h.Abort(nil) })
			b.counts.commits.Store(0)
			b.counts.rollbacks.Store(0)
			b.counts.closes.Store(0)
			b.armed.Store(true)
			result := make(chan error, 1)
			go func() { result <- h.Check() }()
			waitN1Signal(t, b.entered)
			closeResult := make(chan error, 1)
			go func() { closeResult <- h.CloseOwnedForTest(false, context.Canceled) }()
			// The real consumer/driver barrier remains held through outward timeout.
			var closeErr error
			select {
			case closeErr = <-closeResult:
			case <-time.After(4 * time.Second):
				t.Fatal("Close was not outward bounded")
			}
			require.ErrorIs(t, closeErr, access.ErrNativeWikiNamespaceReleaseUnconfirmed)
			require.ErrorIs(t, closeErr, context.Canceled)
			require.Zero(t, b.counts.rollbacks.Load())
			require.Zero(t, b.counts.commits.Load())
			require.Zero(t, b.counts.closes.Load())
			require.Equal(t, 1, pool.Stats().InUse)
			require.False(t, h.Released())
			require.Error(t, h.CloseOwnedForTest(true, nil))
			require.Zero(t, b.counts.rollbacks.Load())
			close(b.release)
			select {
			case err = <-result:
				require.Error(t, err)
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(5 * time.Second):
				t.Fatal("native consumer failed to finish")
			}
			waitN1Signal(t, h.CleanupDone())
			require.EqualValues(t, 1, b.counts.rollbacks.Load())
			require.Zero(t, b.counts.commits.Load())
			require.Zero(t, pool.Stats().InUse)
			require.True(t, h.Released())
			require.ErrorIs(t, h.CloseOwnedForTest(false, nil), access.ErrNativeWikiNamespaceReleaseUnconfirmed)
			before := b.queries.Load()
			require.Error(t, h.Check())
			_, err = h.Documents().GetKnowledgeByIDOnly(h.Context(), "public-doc")
			require.Error(t, err)
			require.Equal(t, before, b.queries.Load())
			fresh := types.WithLegacyReadScope(context.WithValue(documentaccess.Web("B", 99), types.UserIDContextKey, "B"))
			fresh = types.WithLocalSourceContentRead(fresh)
			row, err := f.documents.GetKnowledgeByIDOnly(fresh, "public-doc")
			require.NoError(t, err)
			require.NotNil(t, row, "shared root was not closed by cleanup")
		})
	}
}

func TestNativeWikiN1ScanToRecordIsStillAConsumerLease(t *testing.T) {
	b := &n1DriverBarrier{entered: make(chan struct{}), release: make(chan struct{})}
	f, pool := n1BarrierFixture(t, b)
	var h *access.NativeWikiN1ForTest
	var docSeen, locked atomic.Bool
	unlock := make(chan func(), 1)
	require.NoError(t, f.db.Callback().Query().After("gorm:after_query").Register("test:n1_actual_scan_record_barrier", func(tx *gorm.DB) {
		if h == nil || tx.Statement.Schema == nil {
			return
		}
		if tx.Statement.Schema.Table == "knowledges" {
			docSeen.Store(true)
		}
		if docSeen.Load() && tx.Statement.Schema.Table == "tenants" && locked.CompareAndSwap(false, true) {
			unlock <- h.LockActiveObservationForTest()
		}
	}))
	var err error
	h, err = access.NewNativeWikiN1ForTest(f.db, f.ctx, "public-kb", []string{"public-doc"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Abort(nil) })
	b.counts.rollbacks.Store(0)
	b.counts.commits.Store(0)
	done := make(chan error, 1)
	go func() { done <- h.Check() }()
	var release func()
	select {
	case release = <-unlock:
	case <-time.After(5 * time.Second):
		t.Fatal("post-Scan barrier not reached")
	}
	require.NoError(t, h.WaitRecordForTest(5*time.Second), "actual decisions reached recording, before owning observedMu mutation")
	before := b.queries.Load()
	_, err = h.KBs().GetKnowledgeBaseByIDOnly(h.Context(), "public-kb")
	require.Error(t, err)
	require.Equal(t, before, b.queries.Load(), "pending record cannot admit another query")
	closing := make(chan error, 1)
	go func() { closing <- h.CloseOwnedForTest(true, nil) }()
	select {
	case err = <-closing:
		require.ErrorIs(t, err, access.ErrNativeWikiNamespaceReleaseUnconfirmed)
	case <-time.After(4 * time.Second):
		t.Fatal("bounded cleanup wait failed")
	}
	require.Zero(t, b.counts.rollbacks.Load())
	require.Zero(t, b.counts.commits.Load())
	require.Equal(t, 1, pool.Stats().InUse)
	release()
	select {
	case err = <-done:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("record consumer failed to finish")
	}
	waitN1Signal(t, h.CleanupDone())
	require.EqualValues(t, 1, b.counts.rollbacks.Load())
	require.Zero(t, b.counts.commits.Load())
	require.Zero(t, h.OriginalObservedCount())
	require.Zero(t, h.OriginalVersion())
}

func TestNativeWikiN1LateBeginHasOneCleanupOwner(t *testing.T) {
	b := &n1DriverBarrier{entered: make(chan struct{}), release: make(chan struct{})}
	f, pool := n1BarrierFixture(t, b)
	b.counts.beforeBegin = func() { close(b.entered); <-b.release }
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	type answer struct {
		h   *access.NativeWikiN1ForTest
		err error
	}
	result := make(chan answer, 1)
	go func() {
		h, err := access.NewNativeWikiN1ForTest(f.db, ctx, "public-kb", []string{"public-doc"})
		result <- answer{h, err}
	}()
	waitN1Signal(t, b.entered)
	cancel()
	var a answer
	select {
	case a = <-result:
	case <-time.After(4 * time.Second):
		t.Fatal("late Begin outward wait exceeded one cleanup grace")
	}
	require.NotNil(t, a.h)
	require.ErrorIs(t, a.err, context.Canceled)
	require.ErrorIs(t, a.err, access.ErrNativeWikiNamespaceReleaseUnconfirmed)
	require.EqualValues(t, 1, b.counts.begins.Load())
	require.Zero(t, b.counts.rollbacks.Load())
	require.Equal(t, 1, pool.Stats().InUse)
	close(b.release)
	waitN1Signal(t, a.h.CleanupDone())
	require.EqualValues(t, 1, b.counts.begins.Load())
	require.EqualValues(t, 1, b.counts.rollbacks.Load())
	require.Zero(t, b.counts.commits.Load())
	require.Zero(t, pool.Stats().InUse)
	require.Error(t, a.h.Check())
}
