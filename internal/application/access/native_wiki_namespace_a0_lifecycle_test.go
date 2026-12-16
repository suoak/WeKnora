package access

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// Real database/sql handles over an instrumented test DRIVER, not fabricated
// sql.Rows. These tests cover ownership/consumer lifetime, not SQLite SQL or
// source authority. Native facade/SQLite tests live in access_test separately.
type nativeA0DriverControl struct {
	connectBlock, beginBlock, queryBlock, nextBlock    chan struct{}
	connected, begun, queried, nextEntered             chan struct{}
	connectOnce, beginOnce, queryOnce, nextOnce        sync.Once
	queries, commits, rollbacks, connCloses, rowCloses atomic.Int32
	queryErr, commitErr, rollbackErr, closeErr         error
	completionBlock, completionEntered                 chan struct{}
	completionOnce                                     sync.Once
}
type nativeA0TestConnector struct{ c *nativeA0DriverControl }

func (d nativeA0TestConnector) Driver() driver.Driver { return d }
func (d nativeA0TestConnector) Open(string) (driver.Conn, error) {
	return d.Connect(context.Background())
}

func (d nativeA0TestConnector) Connect(context.Context) (driver.Conn, error) {
	d.c.connectOnce.Do(func() { close(d.c.connected) })
	if d.c.connectBlock != nil {
		<-d.c.connectBlock
	}
	return nativeA0TestConn{d.c}, nil
}

type nativeA0TestConn struct{ c *nativeA0DriverControl }

func (c nativeA0TestConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("test driver prepare forbidden")
}
func (c nativeA0TestConn) Close() error { c.c.connCloses.Add(1); return nil }
func (c nativeA0TestConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c nativeA0TestConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	c.c.beginOnce.Do(func() { close(c.c.begun) })
	if c.c.beginBlock != nil {
		<-c.c.beginBlock
	}
	return nativeA0TestTx{c.c}, nil
}

func (c nativeA0TestConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	c.c.queries.Add(1)
	c.c.queryOnce.Do(func() { close(c.c.queried) })
	if c.c.queryBlock != nil {
		<-c.c.queryBlock
	}
	if c.c.queryErr != nil {
		return nil, c.c.queryErr
	}
	return &nativeA0TestRows{c: c.c}, nil
}

type nativeA0TestTx struct{ c *nativeA0DriverControl }

func (t nativeA0TestTx) Commit() error {
	t.c.commits.Add(1)
	t.completionBarrier()
	return t.c.commitErr
}

func (t nativeA0TestTx) Rollback() error {
	t.c.rollbacks.Add(1)
	t.completionBarrier()
	return t.c.rollbackErr
}

func (t nativeA0TestTx) completionBarrier() {
	if t.c.completionBlock != nil {
		t.c.completionOnce.Do(func() { close(t.c.completionEntered) })
		<-t.c.completionBlock
	}
}

type nativeA0TestRows struct {
	c    *nativeA0DriverControl
	sent bool
}

func (r *nativeA0TestRows) Columns() []string { return []string{"value"} }
func (r *nativeA0TestRows) Close() error      { r.c.rowCloses.Add(1); return r.c.closeErr }
func (r *nativeA0TestRows) Next(out []driver.Value) error {
	if r.sent {
		return io.EOF
	}
	r.c.nextOnce.Do(func() { close(r.c.nextEntered) })
	if r.c.nextBlock != nil {
		<-r.c.nextBlock
	}
	r.sent = true
	out[0] = int64(1)
	return nil
}

func nativeA0Control() *nativeA0DriverControl {
	return &nativeA0DriverControl{connected: make(chan struct{}), begun: make(chan struct{}), queried: make(chan struct{}), nextEntered: make(chan struct{})}
}

func nativeA0Core(t *testing.T, control *nativeA0DriverControl) (*nativeWikiNamespaceA0Owner, *nativeA0Pool, *sql.DB) {
	t.Helper()
	rootPool := sql.OpenDB(nativeA0TestConnector{control})
	rootPool.SetMaxOpenConns(1)
	dialect := sqlite.Open("instrumented-driver-only").(*sqlite.Dialector)
	root := &gorm.DB{Config: &gorm.Config{ConnPool: rootPool, Dialector: dialect}, Statement: &gorm.Statement{Context: context.Background(), ConnPool: rootPool}}
	root.Statement.DB = root
	op, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	life, end := context.WithCancel(context.Background())
	s := &nativeA0State{
		phase: nativeA0Constructing, token: &nativeA0Token{1}, cancel: cancel, lifetime: life, endLifetime: end,
		ready: make(chan struct{}), release: make(chan struct{}), changed: make(chan struct{}), done: make(chan struct{}),
	}
	s.identity = &nativeA0Identity{state: s, token: s.token, generation: 1}
	s.ctx = context.WithValue(op, nativeA0FrameKey{}, s.identity)
	s.initDenials()
	p := &nativeA0Provenance{identity: s.identity, root: root, rootPool: rootPool, rootConfig: root.Config, dialect: dialect, dsn: dialect.DSN}
	hidden := &nativeA0Pool{state: s, provenance: p}
	o := &nativeWikiNamespaceA0Owner{identity: s.identity, state: s, provenance: p, grace: 25 * time.Millisecond}
	go s.ownResources(rootPool)
	t.Cleanup(func() {
		for _, block := range []chan struct{}{control.connectBlock, control.beginBlock, control.queryBlock, control.nextBlock, control.completionBlock} {
			if block != nil {
				select {
				case <-block:
				default:
					close(block)
				}
			}
		}
		_ = o.close(false, nil)
		_ = rootPool.Close()
	})
	return o, hidden, rootPool
}

func nativeA0CoreReady(t *testing.T, o *nativeWikiNamespaceA0Owner, p *nativeA0Pool) {
	nativeA0CoreConstructed(t, o, p)
	require.NoError(t, o.activate())
}

func nativeA0CoreConstructed(t *testing.T, o *nativeWikiNamespaceA0Owner, p *nativeA0Pool) {
	t.Helper()
	select {
	case <-o.state.ready:
	case <-time.After(time.Second):
		t.Fatal("owned Begin did not finish")
	}
	o.state.mu.Lock()
	err := o.state.initErr
	o.state.inventory = true
	o.state.mu.Unlock()
	require.NoError(t, err)
	frame := o.provenance.root.Session(&gorm.Session{NewDB: true, Context: o.state.ctx, Initialized: true}).Session(&gorm.Session{})
	frame.Config.ConnPool = p
	frame.Statement.ConnPool = p
	frame.Statement.DB = frame
	o.provenance.frameConfig = frame.Config
	o.frame = frame
}

func TestNativeWikiA0WholeConsumerDrainPrecedesRollback(t *testing.T) {
	c := nativeA0Control()
	c.nextBlock = make(chan struct{})
	o, p, root := nativeA0Core(t, c)
	nativeA0CoreReady(t, o, p)
	call, err := BeginNativeWikiNamespaceA0FacadeRead(o.frame, o.state.ctx, NativeWikiNamespaceA0Users)
	require.NoError(t, err)
	rows, err := p.QueryContext(call.ReadContext(), "SELECT 1")
	require.NoError(t, err)
	require.NotNil(t, rows)
	consumer := make(chan error, 1)
	go func() {
		var readErr error
		if rows.Next() {
			var n int
			readErr = rows.Scan(&n)
		} else {
			readErr = rows.Err()
		}
		consumer <- call.Finish(readErr)
	}()
	<-c.nextEntered
	closed := make(chan error, 1)
	go func() { closed <- o.close(false, nil) }()
	select {
	case err := <-closed:
		require.ErrorIs(t, err, ErrNativeWikiNamespaceReleaseUnconfirmed)
	case <-time.After(time.Second):
		t.Fatal("Close wait exceeded bounded grace")
	}
	require.Zero(t, c.rollbacks.Load(), "operation cancellation is not raw Tx lifetime cancellation")
	require.Zero(t, c.commits.Load())
	require.Zero(t, c.connCloses.Load())
	// No owner registry Close may race the paused actual Next/Scan. The SQL
	// cancellation auto-close itself is also blocked by this driver Next.
	require.Zero(t, c.rowCloses.Load())
	require.ErrorIs(t, o.close(true, nil), ErrNativeWikiNamespaceReleaseUnconfirmed, "repeated Close must not launch another finalizer")
	close(c.nextBlock)
	require.Error(t, <-consumer)
	select {
	case <-o.state.done:
	case <-time.After(time.Second):
		t.Fatal("sole finalizer did not complete after consumer end")
	}
	require.EqualValues(t, 1, c.rollbacks.Load())
	require.Zero(t, c.commits.Load())
	require.NoError(t, root.Ping(), "cleanup did not close shared root")
}

func TestNativeWikiA0OneQueryCapAndLateRowsDiscard(t *testing.T) {
	for _, mode := range []string{"second_query", "late_query"} {
		t.Run(mode, func(t *testing.T) {
			c := nativeA0Control()
			if mode == "late_query" {
				c.queryBlock = make(chan struct{})
			}
			o, p, _ := nativeA0Core(t, c)
			nativeA0CoreReady(t, o, p)
			call, err := BeginNativeWikiNamespaceA0FacadeRead(o.frame, o.state.ctx, NativeWikiNamespaceA0Users)
			require.NoError(t, err)
			if mode == "second_query" {
				rows, err := p.QueryContext(call.ReadContext(), "first")
				require.NoError(t, err)
				second, err := p.QueryContext(call.ReadContext(), "nested")
				require.ErrorIs(t, err, ErrNativeWikiNamespaceUnsupportedTerminal)
				require.Nil(t, second)
				require.EqualValues(t, 1, c.queries.Load())
				require.Zero(t, c.rowCloses.Load(), "cap refusal must not close the first live consumer")
				require.NoError(t, rows.Close())
				require.Error(t, call.Finish(nil))
				require.Error(t, o.close(false, nil))
			} else {
				result := make(chan error, 1)
				go func() {
					rows, err := p.QueryContext(call.ReadContext(), "late")
					if rows != nil {
						result <- errors.New("late rows exposed")
						return
					}
					result <- err
				}()
				<-c.queried
				require.ErrorIs(t, o.close(false, nil), ErrNativeWikiNamespaceReleaseUnconfirmed)
				require.Zero(t, c.rollbacks.Load())
				close(c.queryBlock)
				require.ErrorIs(t, <-result, ErrNativeWikiNamespaceExpired)
				require.Error(t, call.Finish(nil))
				select {
				case <-o.state.done:
				case <-time.After(time.Second):
					t.Fatal("late driver finalization did not drain")
				}
				require.EqualValues(t, 1, c.queries.Load())
				require.EqualValues(t, 1, c.rollbacks.Load())
				require.Positive(t, c.rowCloses.Load())
			}
		})
	}
}

func TestNativeWikiA0LateAcquisitionAndBeginStayQuarantined(t *testing.T) {
	for _, mode := range []string{"acquisition", "begin"} {
		t.Run(mode, func(t *testing.T) {
			c := nativeA0Control()
			block := make(chan struct{})
			if mode == "acquisition" {
				c.connectBlock = block
			} else {
				c.beginBlock = block
			}
			o, _, _ := nativeA0Core(t, c)
			if mode == "acquisition" {
				<-c.connected
			} else {
				<-c.begun
			}
			require.ErrorIs(t, o.close(false, nil), ErrNativeWikiNamespaceReleaseUnconfirmed)
			require.Error(t, o.activate())
			require.Zero(t, c.commits.Load())
			require.Zero(t, c.rollbacks.Load())
			close(block)
			select {
			case <-o.state.done:
			case <-time.After(time.Second):
				t.Fatal("late construction resource was not quarantined/cleaned")
			}
			require.Zero(t, c.commits.Load())
			require.LessOrEqual(t, c.rollbacks.Load(), int32(1))
			require.ErrorIs(t, o.close(true, nil), ErrNativeWikiNamespaceReleaseUnconfirmed)
		})
	}
}

func TestNativeWikiA0DeniedTerminalsAndMethodSet(t *testing.T) {
	c := nativeA0Control()
	o, p, _ := nativeA0Core(t, c)
	nativeA0CoreReady(t, o, p)
	_, commit := any(p).(gorm.TxCommitter)
	require.False(t, commit)
	_, begin := any(p).(gorm.ConnPoolBeginner)
	require.False(t, begin)
	_, getter := any(p).(interface{ GetDBConn() (*sql.DB, error) })
	require.False(t, getter)
	for _, ctx := range []context.Context{nil, context.Background()} {
		_, err := p.ExecContext(ctx, "denied")
		require.Error(t, err)
		_, err = p.PrepareContext(ctx, "denied")
		require.Error(t, err)
		row := p.QueryRowContext(ctx, "denied")
		require.NotNil(t, row)
		if ctx == nil {
			require.ErrorIs(t, row.Scan(), ErrNativeWikiNamespaceNilContext)
		} else {
			require.ErrorIs(t, row.Scan(), ErrNativeWikiNamespaceUnsupportedTerminal)
		}
	}
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, p.QueryRowContext(cancelCtx, "denied").Err(), context.Canceled)
	require.Zero(t, c.queries.Load())
	require.Error(t, o.close(false, nil))
	require.ErrorIs(t, p.QueryRowContext(nil, "denied").Err(), ErrNativeWikiNamespaceNilContext, "closed owner must retain nil sentinel fidelity")
	require.ErrorIs(t, (*nativeA0Pool)(nil).QueryRowContext(nil, "denied").Err(), ErrNativeWikiNamespaceNilContext)
	require.ErrorIs(t, (&nativeA0Pool{}).QueryRowContext(context.Background(), "denied").Err(), ErrNativeWikiNamespaceUnsupportedTerminal)
}

func TestNativeWikiA0ConcurrentCallsAndExpiredContextRefuse(t *testing.T) {
	c := nativeA0Control()
	o, p, _ := nativeA0Core(t, c)
	nativeA0CoreReady(t, o, p)
	first, err := BeginNativeWikiNamespaceA0FacadeRead(o.frame, o.state.ctx, NativeWikiNamespaceA0Users)
	require.NoError(t, err)
	second, err := BeginNativeWikiNamespaceA0FacadeRead(o.frame, o.state.ctx, NativeWikiNamespaceA0Tenants)
	require.ErrorIs(t, err, ErrNativeWikiNamespaceBusy)
	require.Nil(t, second)
	require.ErrorIs(t, first.Finish(nil), ErrNativeWikiNamespaceBusy)
	rows, err := p.QueryContext(first.ReadContext(), "stale")
	require.Error(t, err)
	require.Nil(t, rows)
	require.Zero(t, c.queries.Load())
	require.Error(t, o.close(false, nil))
	require.Zero(t, c.commits.Load())
}

func TestNativeWikiA0ForeignFramePoolAndCallContextRefuse(t *testing.T) {
	c := nativeA0Control()
	o, p, _ := nativeA0Core(t, c)
	nativeA0CoreReady(t, o, p)
	otherControl := nativeA0Control()
	other, otherPool, _ := nativeA0Core(t, otherControl)
	nativeA0CoreReady(t, other, otherPool)
	call, err := BeginNativeWikiNamespaceA0FacadeRead(other.frame, other.state.ctx, NativeWikiNamespaceA0Users)
	require.NoError(t, err)
	rows, err := p.QueryContext(call.ReadContext(), "foreign")
	require.Error(t, err)
	require.Nil(t, rows)
	require.Error(t, CheckNativeWikiNamespaceA0RepositoryRead(o.frame, call.ReadContext(), NativeWikiNamespaceA0Users, o.provenance.root))
	grafted := o.frame.Session(&gorm.Session{Context: o.state.ctx, Initialized: true})
	grafted.Statement.ConnPool = otherPool
	_, err = BeginNativeWikiNamespaceA0FacadeRead(grafted, o.state.ctx, NativeWikiNamespaceA0Users)
	require.Error(t, err)
	require.Error(t, call.Finish(errors.New("test owned call abandoned")))
	require.Zero(t, c.queries.Load())
	require.Zero(t, otherControl.queries.Load())
	require.NoError(t, o.close(true, nil))
	require.Error(t, other.close(false, nil))
}

func TestNativeWikiA0CleanupInventoryHasNoRootOrExecutableReadSurface(t *testing.T) {
	typ := reflect.TypeOf(nativeA0State{})
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		require.NotEqual(t, reflect.TypeOf((*gorm.DB)(nil)), field.Type, "cleanup must not retain a GORM root/frame")
		if field.Type == reflect.TypeOf((*sql.DB)(nil)) {
			require.True(t, field.Name == "deny" || field.Name == "denyNil", "unexpected cleanup database %s", field.Name)
		}
		if field.Type.Kind() == reflect.Func {
			require.True(t, field.Name == "cancel" || field.Name == "endLifetime", "cleanup must not carry a read callback")
		}
	}
}

func TestNativeWikiA0BlockedCompletionStaysReleaseUnconfirmed(t *testing.T) {
	for _, commit := range []bool{false, true} {
		name := "rollback"
		if commit {
			name = "commit"
		}
		t.Run(name, func(t *testing.T) {
			c := nativeA0Control()
			c.completionBlock = make(chan struct{})
			c.completionEntered = make(chan struct{})
			o, p, root := nativeA0Core(t, c)
			nativeA0CoreReady(t, o, p)
			done := make(chan error, 1)
			go func() { done <- o.close(commit, nil) }()
			<-c.completionEntered
			require.ErrorIs(t, <-done, ErrNativeWikiNamespaceReleaseUnconfirmed)
			require.NoError(t, o.state.lifetime.Err(), "private Tx lifetime must not be canceled to force completion")
			require.ErrorIs(t, o.close(commit, nil), ErrNativeWikiNamespaceReleaseUnconfirmed)
			require.EqualValues(t, 1, c.commits.Load()+c.rollbacks.Load(), "repeated Close cannot create another release worker")
			close(c.completionBlock)
			select {
			case <-o.state.done:
			case <-time.After(time.Second):
				t.Fatal("owned release did not finish")
			}
			require.NoError(t, root.Ping())
		})
	}
}

func TestNativeWikiA0DriverAndCompletionErrorIdentity(t *testing.T) {
	for _, mode := range []string{"query", "row_close", "commit", "rollback"} {
		t.Run(mode, func(t *testing.T) {
			c := nativeA0Control()
			failure := errors.New("original A0 driver cause")
			switch mode {
			case "query":
				c.queryErr = failure
			case "row_close":
				c.closeErr = failure
			case "commit":
				c.commitErr = failure
			case "rollback":
				c.rollbackErr = failure
			}
			o, p, _ := nativeA0Core(t, c)
			nativeA0CoreReady(t, o, p)
			if mode == "query" || mode == "row_close" {
				call, err := BeginNativeWikiNamespaceA0FacadeRead(o.frame, o.state.ctx, NativeWikiNamespaceA0Users)
				require.NoError(t, err)
				rows, readErr := p.QueryContext(call.ReadContext(), "read")
				if rows != nil {
					readErr = errors.Join(readErr, rows.Close())
				}
				require.ErrorIs(t, call.Finish(readErr), failure)
			}
			err := o.close(mode == "commit", nil)
			require.ErrorIs(t, err, failure)
		})
	}
}

func TestNativeWikiA0GenerationBindingsRefuseBeforeDriver(t *testing.T) {
	for _, mode := range []string{"zero", "wrong_generation", "stale_generation", "foreign_owner", "token_mismatch", "grafted_same_tuple"} {
		t.Run(mode, func(t *testing.T) {
			control := nativeA0Control()
			o, pool, _ := nativeA0Core(t, control)
			nativeA0CoreConstructed(t, o, pool)
			good := o.identity
			bad := *good
			switch mode {
			case "zero":
				bad.generation = 0
			case "wrong_generation":
				bad.generation = 2
			case "stale_generation":
				bad.generation = 3
			case "foreign_owner":
				bad.state = &nativeA0State{}
			case "token_mismatch":
				bad.token = &nativeA0Token{1}
			}
			require.False(t, nativeA0IdentityValid(o.state, &bad), "a copied record is not the issued generation")
			if mode == "zero" || mode == "wrong_generation" || mode == "stale_generation" {
				// Exercise the numeric check independently of record pointer mismatch.
				saved := o.state.identity
				o.state.identity = &bad
				require.False(t, nativeA0IdentityValid(o.state, &bad))
				o.state.identity = saved
			}
			o.provenance.identity = &bad
			require.Error(t, CheckNativeWikiNamespaceA0RepositoryFactory(o.frame, o.provenance.root))
			require.Error(t, o.activate())
			_, err := BeginNativeWikiNamespaceA0FacadeRead(o.frame, o.state.ctx, NativeWikiNamespaceA0Users)
			require.Error(t, err)
			o.provenance.identity = good
			graftedFrame := o.frame.Session(&gorm.Session{Context: context.WithValue(o.state.ctx, nativeA0FrameKey{}, &bad), Initialized: true})
			require.Error(t, CheckNativeWikiNamespaceA0RepositoryFactory(graftedFrame, o.provenance.root))
			o.identity = &bad
			require.Error(t, o.activate(), "owner record must match too")
			o.identity = good
			require.NoError(t, o.activate())
			require.Error(t, o.activate(), "same owner/frame cannot reactivate")
			call, err := BeginNativeWikiNamespaceA0FacadeRead(o.frame, o.state.ctx, NativeWikiNamespaceA0Users)
			require.NoError(t, err)
			call.identity = &bad
			require.Error(t, CheckNativeWikiNamespaceA0RepositoryRead(o.frame, call.ReadContext(), NativeWikiNamespaceA0Users, o.provenance.root))
			rows, err := pool.QueryContext(call.ReadContext(), "generation denied")
			require.Error(t, err)
			require.Nil(t, rows)
			call.identity = good
			originalContext := call.ctx
			call.ctx = context.WithValue(call.ctx, nativeA0FrameKey{}, &bad)
			require.Error(t, CheckNativeWikiNamespaceA0RepositoryRead(o.frame, call.ctx, NativeWikiNamespaceA0Users, o.provenance.root))
			rows, err = pool.QueryContext(call.ctx, "context generation denied")
			require.Error(t, err)
			require.Nil(t, rows)
			call.ctx = originalContext
			require.NoError(t, call.Finish(nil))
			require.Zero(t, control.queries.Load())
			require.NoError(t, o.close(true, nil))
			require.Error(t, o.activate())
			_, err = BeginNativeWikiNamespaceA0FacadeRead(o.frame, o.state.ctx, NativeWikiNamespaceA0Users)
			require.Error(t, err)
		})
	}
}

func TestNativeWikiA0NilTransactionRefusesBeforeDriver(t *testing.T) {
	control := nativeA0Control()
	o, pool, _ := nativeA0Core(t, control)
	nativeA0CoreConstructed(t, o, pool)
	o.state.mu.Lock()
	tx := o.state.tx
	o.state.tx = nil
	o.state.mu.Unlock()
	require.Error(t, o.activate())
	o.state.mu.Lock()
	o.state.tx = tx
	o.state.mu.Unlock()
	require.NoError(t, o.activate())
	call, err := BeginNativeWikiNamespaceA0FacadeRead(o.frame, o.state.ctx, NativeWikiNamespaceA0Users)
	require.NoError(t, err)
	o.state.mu.Lock()
	o.state.tx = nil
	o.state.mu.Unlock()
	rows, err := pool.QueryContext(call.ReadContext(), "nil tx denied")
	require.ErrorIs(t, err, ErrNativeWikiNamespaceUnsupportedProfile)
	require.Nil(t, rows)
	require.Zero(t, control.queries.Load())
	o.state.mu.Lock()
	o.state.tx = tx // restore owned cleanup inventory, never substitute another Tx
	o.state.mu.Unlock()
	require.ErrorIs(t, call.Finish(nil), ErrNativeWikiNamespaceUnsupportedProfile)
	require.ErrorIs(t, o.close(false, nil), ErrNativeWikiNamespaceUnsupportedProfile)
	require.EqualValues(t, 1, control.rollbacks.Load())
}

func TestNativeWikiA0QuarantineRemainsAfterLateCompletion(t *testing.T) {
	control := nativeA0Control()
	control.beginBlock = make(chan struct{})
	o, pool, _ := nativeA0Core(t, control)
	<-control.begun
	require.ErrorIs(t, o.close(false, nil), ErrNativeWikiNamespaceReleaseUnconfirmed)
	close(control.beginBlock)
	select {
	case <-o.state.done:
	case <-time.After(time.Second):
		t.Fatal("late cleanup did not finish")
	}
	o.state.mu.Lock()
	phase, quarantined, releaseErr := o.state.phase, o.state.quarantined, o.state.releaseErr
	o.state.mu.Unlock()
	require.Equal(t, nativeA0Quarantined, phase)
	require.True(t, quarantined)
	require.ErrorIs(t, releaseErr, ErrNativeWikiNamespaceReleaseUnconfirmed)
	require.ErrorIs(t, o.close(true, nil), ErrNativeWikiNamespaceReleaseUnconfirmed)
	require.Error(t, o.activate())
	rows, err := pool.QueryContext(o.state.ctx, "quarantine denied")
	require.Error(t, err)
	require.Nil(t, rows)
	require.Zero(t, control.queries.Load())
	require.Zero(t, control.commits.Load())
	require.EqualValues(t, 1, control.rollbacks.Load())
}
