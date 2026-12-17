package access_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// Real SQLite delegation only. Barriers pause the actual BeginTx driver
// boundary; no fabricated Rows, successful callbacks or source receipts.
type d1AdmissionBarrier struct {
	counts                 k1AcquisitionCounts
	armed                  atomic.Bool
	after                  bool
	entered, release       chan struct{}
	life                   chan context.Context
	once, released         sync.Once
	queries                atomic.Int32
	pauseEnd               atomic.Bool
	endEntered, endRelease chan struct{}
	endOnce, endReleased   sync.Once
}

func (b *d1AdmissionBarrier) unblock()    { b.released.Do(func() { close(b.release) }) }
func (b *d1AdmissionBarrier) unblockEnd() { b.endReleased.Do(func() { close(b.endRelease) }) }

type d1AdmissionConnector struct {
	k1CountingConnector
	b *d1AdmissionBarrier
}

func (c d1AdmissionConnector) Connect(ctx context.Context) (driver.Conn, error) {
	raw, err := c.k1CountingConnector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &d1AdmissionConn{raw, c.b}, nil
}

type d1AdmissionConn struct {
	driver.Conn
	b *d1AdmissionBarrier
}

func (c *d1AdmissionConn) BeginTx(ctx context.Context, o driver.TxOptions) (driver.Tx, error) {
	if !c.b.armed.Load() {
		return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, o)
	}
	pause := func() { c.b.once.Do(func() { c.b.life <- ctx; close(c.b.entered); <-c.b.release }) }
	if !c.b.after {
		pause()
	}
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, o)
	if c.b.after && err == nil {
		pause()
	}
	if err == nil && c.b.pauseEnd.Load() {
		tx = &d1AdmissionEndTx{tx, c.b}
	}
	return tx, err
}

type d1AdmissionEndTx struct {
	driver.Tx
	b *d1AdmissionBarrier
}

func (t *d1AdmissionEndTx) Commit() error {
	t.b.endOnce.Do(func() { close(t.b.endEntered); <-t.b.endRelease })
	return t.Tx.Commit()
}
func (c *d1AdmissionConn) QueryContext(ctx context.Context, q string, a []driver.NamedValue) (driver.Rows, error) {
	if c.b.armed.Load() {
		c.b.queries.Add(1)
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, a)
}
func (c *d1AdmissionConn) ExecContext(ctx context.Context, q string, a []driver.NamedValue) (driver.Result, error) {
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, a)
}

func d1AdmissionFixture(t *testing.T, after bool) (*access.NativeD1PrefixForTest, *d1AdmissionBarrier, *sql.DB) {
	t.Helper()
	base := documentaccess.NewFromMigratedTemplate(t)
	b := &d1AdmissionBarrier{after: after, entered: make(chan struct{}), release: make(chan struct{}), life: make(chan context.Context, 1), endEntered: make(chan struct{}), endRelease: make(chan struct{})}
	pool := sql.OpenDB(d1AdmissionConnector{k1CountingConnector{base.DB.Dialector.(*sqlite.Dialector).DSN, &b.counts}, b})
	pool.SetMaxOpenConns(1)
	pool.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	root := base.DB.Session(&gorm.Session{NewDB: true, Initialized: true})
	root.Config.ConnPool = pool
	root.Statement.ConnPool = pool
	root.Statement.DB = root
	f := n1RealOnDB(t, true, root)
	h, err := access.NewNativeD1PrefixForTest(f.db, f.ctx)
	require.NoError(t, err)
	b.counts.begins.Store(0)
	b.counts.commits.Store(0)
	b.counts.rollbacks.Store(0)
	b.armed.Store(true)
	t.Cleanup(func() { b.unblock(); b.unblockEnd(); _ = h.Abort(nil); waitN1Signal(t, h.Done()) })
	return h, b, pool
}

func TestD1AdmissionRejectsBeforeBegin(t *testing.T) {
	for _, mode := range []string{"wrong_user", "wrong_kb", "wrong_document", "web_pending", "expired", "reserved_cancel_before_delivery"} {
		t.Run(mode, func(t *testing.T) {
			h, b, _ := d1AdmissionFixture(t, false)
			b.unblock() // unexpected Begin must fail assertions, never hang a rejection control
			var err error
			switch mode {
			case "wrong_user":
				row, e := h.User(h.Context(), "A")
				require.Nil(t, row)
				err = e
			case "wrong_kb":
				row, e := h.KB("unselected-kb")
				require.Nil(t, row)
				err = e
			case "wrong_document":
				row, e := h.Document("unplanned-document")
				require.Nil(t, row)
				err = e
			case "web_pending":
				h.InvalidWebPending()
				row, e := h.User(h.Context(), "B")
				require.Nil(t, row)
				err = e
			case "expired":
				h.Cancel()
				row, e := h.User(h.Context(), "B")
				require.Nil(t, row)
				err = e
				require.ErrorIs(t, err, context.Canceled)
			case "reserved_cancel_before_delivery":
				err = h.CancelReservedBeforeDelivery()
				require.ErrorIs(t, err, context.Canceled)
			}
			require.Error(t, err)
			s := h.Snapshot()
			require.False(t, s.Busy)
			require.False(t, s.Tx)
			require.False(t, s.Current)
			require.False(t, s.Pending)
			require.Zero(t, b.counts.begins.Load())
			require.Zero(t, b.queries.Load())
			_ = h.Abort(err)
			waitN1Signal(t, h.Done())
			s = h.Snapshot()
			require.False(t, s.Busy)
			require.False(t, s.Tx)
			require.False(t, s.Current)
			require.False(t, s.Pending)
		})
	}
}

func TestD1AdmissionEndRevalidatesPoisonAndCancel(t *testing.T) {
	for _, mode := range []string{"busy_during_commit", "cancel_during_commit"} {
		t.Run(mode, func(t *testing.T) {
			h, b, pool := d1AdmissionFixture(t, true)
			b.unblock()
			b.pauseEnd.Store(true)
			ctx, cancel := context.WithCancel(h.Context())
			defer cancel()
			type callResult struct {
				hasRow bool
				err    error
			}
			result := make(chan callResult, 1)
			go func() { row, err := h.User(ctx, "B"); result <- callResult{row != nil, err} }()
			waitN1Signal(t, b.endEntered)
			raw := <-b.life
			s := h.Snapshot()
			require.True(t, s.Busy)
			require.True(t, s.Tx)
			require.False(t, s.Current)
			if mode == "busy_during_commit" {
				row, err := h.User(h.Context(), "B")
				require.Nil(t, row)
				require.ErrorIs(t, err, access.ErrNativeWikiNamespaceBusy)
			} else {
				cancel()
			}
			require.NoError(t, raw.Err(), "only the sole owner ends raw life after actual Tx completion")
			b.unblockEnd()
			select {
			case r := <-result:
				require.False(t, r.hasRow)
				if mode == "busy_during_commit" {
					require.ErrorIs(t, r.err, access.ErrNativeWikiNamespaceBusy)
				} else {
					require.ErrorIs(t, r.err, context.Canceled)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("end acknowledgement did not settle")
			}
			_ = h.Abort(nil)
			waitN1Signal(t, h.Done())
			s = h.Snapshot()
			require.False(t, s.Busy)
			require.False(t, s.Tx)
			require.False(t, s.Current)
			require.False(t, s.Pending)
			require.EqualValues(t, 1, b.counts.begins.Load())
			require.EqualValues(t, 1, b.counts.commits.Load())
			require.Zero(t, b.counts.rollbacks.Load())
			require.EqualValues(t, 2, b.queries.Load())
			require.Zero(t, pool.Stats().InUse)
		})
	}
}

func TestD1AdmissionDeliveredBeginOwnership(t *testing.T) {
	for _, mode := range []string{"busy", "cancel_before_driver_begin", "cancel_after_driver_begin", "late_begin_return"} {
		t.Run(mode, func(t *testing.T) {
			h, b, pool := d1AdmissionFixture(t, mode != "cancel_before_driver_begin")
			ctx, cancel := context.WithCancel(h.Context())
			defer cancel()
			type callResult struct {
				hasRow bool
				err    error
			}
			result := make(chan callResult, 1)
			go func() { row, err := h.User(ctx, "B"); result <- callResult{row != nil, err} }()
			waitN1Signal(t, b.entered)
			raw := <-b.life
			_, hasDeadline := raw.Deadline()
			require.False(t, hasDeadline, "raw Tx lifetime must not inherit the operation deadline")
			if mode == "busy" {
				row, err := h.User(h.Context(), "B")
				require.Nil(t, row)
				require.ErrorIs(t, err, access.ErrNativeWikiNamespaceBusy)
			} else {
				cancel()
			}
			if mode == "late_begin_return" {
				select {
				case r := <-result:
					require.False(t, r.hasRow)
					require.ErrorIs(t, r.err, access.ErrNativeWikiNamespaceReleaseUnconfirmed)
					require.ErrorIs(t, r.err, context.Canceled)
				case <-time.After(5 * time.Second):
					t.Fatal("late Begin was not bounded")
				}
				s := h.Snapshot()
				require.True(t, s.Quarantined)
				require.True(t, s.Pending)
				require.True(t, s.Busy)
				require.False(t, s.Current)
				require.NoError(t, raw.Err())
				require.Zero(t, b.counts.rollbacks.Load())
				connects := b.counts.connects.Load()
				require.Error(t, h.AttemptFrame())
				require.Equal(t, connects, b.counts.connects.Load())
				row, err := h.User(h.Context(), "B")
				require.Nil(t, row)
				require.Error(t, err)
				b.unblock()
				waitN1Signal(t, h.Done())
			} else {
				require.NoError(t, raw.Err(), "operation cancellation must not end the raw Tx before its owner settles Begin")
				b.unblock()
				select {
				case r := <-result:
					require.False(t, r.hasRow)
					require.Error(t, r.err)
					if mode != "busy" {
						require.ErrorIs(t, r.err, context.Canceled)
					} else {
						require.ErrorIs(t, r.err, access.ErrNativeWikiNamespaceBusy)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("Begin cancellation did not settle")
				}
				_ = h.Abort(nil)
				waitN1Signal(t, h.Done())
			}
			s := h.Snapshot()
			require.False(t, s.Busy)
			require.False(t, s.Tx)
			require.False(t, s.Current)
			require.False(t, s.Pending)
			require.EqualValues(t, 1, b.counts.begins.Load())
			require.EqualValues(t, 1, b.counts.rollbacks.Load())
			require.Zero(t, b.counts.commits.Load())
			require.Zero(t, b.queries.Load())
			require.Zero(t, pool.Stats().InUse)
			require.Error(t, raw.Err(), "sole owner ends raw lifetime after raw transaction completion")
		})
	}
}
