package access

import (
	"context"
	"database/sql/driver"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Protocol tests use actual driver/Rows resources from k1Core, not an issued
// GORM/source authority positive. Existing genuine migrated positives remain.
func k1UnitCompleteSteps(t *testing.T, p *nativeA0Pool, c *NativeWikiNamespaceA0Call, hook *gorm.DB) *types.KnowledgeBase {
	t.Helper()
	row := k1UnitHook(t, p, c, hook)
	for _, kind := range nativeKBGrammar[1:] {
		require.NoError(t, p.NativeWikiNamespaceKBStepBegin(hook, "kb", kind))
		k1UnitConsume(t, p, c)
		require.NoError(t, p.NativeWikiNamespaceKBStepEnd(hook, "kb", kind, nil))
	}
	return row
}

func TestNativeWikiK1WrongEndIsTerminalBeforeAnyRetry(t *testing.T) {
	for _, mode := range []string{"kind", "kb", "context", "hook_phase"} {
		t.Run(mode, func(t *testing.T) {
			control := nativeA0Control()
			o, p, c, hook := k1Core(t, control)
			k1UnitHook(t, p, c, hook)
			require.NoError(t, p.NativeWikiNamespaceKBStepBegin(hook, "kb", types.NativeWikiKBPrivateOwner))
			k1UnitConsume(t, p, c) // returned/closed actual Rows; safe completion edge
			pending := c.kb.current
			endDB, endKB, endKind := hook, "kb", types.NativeWikiKBPrivateOwner
			switch mode {
			case "kind":
				endKind = types.NativeWikiKBEvaluation
			case "kb":
				endKB = "foreign"
			case "context":
				endDB = hook.WithContext(context.WithValue(c.ctx, struct{}{}, "not-the-call-context"))
			case "hook_phase":
				o.state.mu.Lock()
				c.kb.entered = false
				o.state.mu.Unlock()
			}
			err := p.NativeWikiNamespaceKBStepEnd(endDB, endKB, endKind, nil)
			require.Error(t, err)
			if mode == "hook_phase" {
				o.state.mu.Lock()
				c.kb.entered = true
				o.state.mu.Unlock()
			} // fault repaired, poison NEVER reset
			require.Same(t, pending, c.kb.current)
			require.Equal(t, 1, c.kb.next)
			require.Error(t, p.NativeWikiNamespaceKBStepEnd(hook, "kb", types.NativeWikiKBPrivateOwner, nil))
			require.Error(t, p.NativeWikiNamespaceKBStepBegin(hook, "kb", types.NativeWikiKBEvaluation))
			rows, retryErr := p.QueryContext(c.ctx, "retry denied")
			require.Error(t, retryErr)
			require.Nil(t, rows)
			require.EqualValues(t, 2, control.queries.Load())
			require.Same(t, pending, c.kb.current)
			require.Error(t, c.Finish(nil))
			require.Error(t, o.close(true, nil))
			require.Zero(t, control.commits.Load())
			require.EqualValues(t, 1, control.rollbacks.Load())
		})
	}
}

func TestNativeWikiK1ConsumeNeedsAttemptedRegisteredPair(t *testing.T) {
	for _, mode := range []string{"unattempted_success", "unattempted_error", "attempted_missing_row", "row_without_attempt"} {
		t.Run(mode, func(t *testing.T) {
			control := nativeA0Control()
			o, p, c, hook := k1Core(t, control)
			k1UnitHook(t, p, c, hook)
			require.NoError(t, p.NativeWikiNamespaceKBStepBegin(hook, "kb", types.NativeWikiKBPrivateOwner))
			if mode == "attempted_missing_row" || mode == "row_without_attempt" {
				k1UnitConsume(t, p, c)
			}
			step := c.kb.current
			var cause error
			switch mode {
			case "unattempted_error":
				cause = errors.New("original before-driver refusal")
			case "attempted_missing_row":
				step.rows = nil // registry still retains actual closed Rows for Finish
			case "row_without_attempt":
				step.attempted = false
			}
			err := p.kbConsume(c, step, cause)
			require.Error(t, err)
			if cause != nil {
				require.ErrorIs(t, err, cause)
			} else {
				require.ErrorIs(t, err, ErrNativeWikiNamespaceUnsupportedTerminal)
			}
			require.Equal(t, 1, c.kb.next)
			require.Same(t, step, c.kb.current)
			before := control.queries.Load()
			_, err = p.QueryContext(c.ctx, "no recovery")
			require.Error(t, err)
			require.Equal(t, before, control.queries.Load())
			require.Error(t, c.Finish(err))
			require.Error(t, o.close(true, nil))
			require.Zero(t, control.commits.Load())
		})
	}
}

func TestNativeWikiK1ConsumeWhileDriverActivePoisonsWithoutClosingConsumer(t *testing.T) {
	control := nativeA0Control()
	o, p, c, hook := k1Core(t, control)
	k1UnitHook(t, p, c, hook)
	require.NoError(t, p.NativeWikiNamespaceKBStepBegin(hook, "kb", types.NativeWikiKBPrivateOwner))
	control.queryBlock = make(chan struct{})
	control.queried = make(chan struct{})
	control.queryOnce = sync.Once{}
	result := make(chan error, 1)
	go func() {
		rows, err := p.QueryContext(c.ctx, "pending real driver")
		if rows != nil {
			result <- errors.New("poisoned late Rows exposed")
			return
		}
		result <- err
	}()
	<-control.queried
	require.Error(t, p.kbConsume(c, c.kb.current, nil))
	require.EqualValues(t, 1, control.rowCloses.Load(), "only the completed outer row is closed")
	require.Zero(t, control.rollbacks.Load())
	close(control.queryBlock)
	require.Error(t, <-result)
	require.Error(t, p.NativeWikiNamespaceKBStepEnd(hook, "kb", types.NativeWikiKBPrivateOwner, nil))
	require.Error(t, c.Finish(nil))
	require.Error(t, o.close(true, nil))
	require.EqualValues(t, 2, control.queries.Load())
	require.EqualValues(t, 1, control.rollbacks.Load())
	require.Zero(t, control.commits.Load())
}

type (
	k1CloseGate struct {
		entered, release chan struct{}
		once             sync.Once
		control          *nativeA0DriverControl
	}
	k1CloseConnector struct {
		base driver.Connector
		gate *k1CloseGate
	}
)

func (c k1CloseConnector) Driver() driver.Driver { return c.base.Driver() }
func (c k1CloseConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.base.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &k1CloseConn{conn, c.gate}, nil
}

type k1CloseConn struct {
	driver.Conn
	gate *k1CloseGate
}

func (c *k1CloseConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}

func (c *k1CloseConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
	if err != nil {
		return nil, err
	}
	if c.gate.control.queries.Load() == 2 {
		return &k1GateRows{rows, c.gate}, nil
	}
	return rows, nil
}

type k1GateRows struct {
	driver.Rows
	gate *k1CloseGate
}

func (r *k1GateRows) Close() error {
	r.gate.once.Do(func() { close(r.gate.entered) })
	<-r.gate.release
	return r.Rows.Close()
}

func TestNativeWikiK1CompletionInProgressRejectsRetryWithoutConsumerRace(t *testing.T) {
	control := nativeA0Control()
	gate := &k1CloseGate{entered: make(chan struct{}), release: make(chan struct{}), control: control}
	var release sync.Once
	unblock := func() { release.Do(func() { close(gate.release) }) }
	o, p, c, hook := k1Core(t, control, k1CloseConnector{nativeA0TestConnector{control}, gate})
	t.Cleanup(unblock) // release barrier BEFORE k1Core's consumer-cleanup fallback
	k1UnitHook(t, p, c, hook)
	require.NoError(t, p.NativeWikiNamespaceKBStepBegin(hook, "kb", types.NativeWikiKBPrivateOwner))
	rows, err := p.QueryContext(c.ctx, "returned step Rows")
	require.NoError(t, err)
	require.NotNil(t, rows)
	// No Next/Scan consumer is running: the genuine Rows.Close completion is
	// paused, so a second End must poison without racing/closing a consumer.
	done := make(chan error, 1)
	go func() { done <- p.NativeWikiNamespaceKBStepEnd(hook, "kb", types.NativeWikiKBPrivateOwner, nil) }()
	select {
	case <-gate.entered:
	case <-time.After(time.Second):
		t.Fatal("Close checkpoint not entered")
	}
	require.Error(t, p.NativeWikiNamespaceKBStepEnd(hook, "kb", types.NativeWikiKBPrivateOwner, nil))
	require.EqualValues(t, 1, control.rowCloses.Load())
	require.Zero(t, control.rollbacks.Load())
	unblock()
	require.Error(t, <-done)
	require.Same(t, rows, c.kb.current.rows)
	require.Equal(t, 1, c.kb.next)
	require.Error(t, p.NativeWikiNamespaceKBStepBegin(hook, "kb", types.NativeWikiKBEvaluation))
	require.Error(t, c.Finish(nil))
	require.Error(t, o.close(true, nil))
	require.Zero(t, control.commits.Load())
}

func TestNativeWikiK1ActiveCompletedResultBindingAndIDDrift(t *testing.T) {
	for _, mode := range []string{"current", "wrong_pointer", "same_pointer_id_drift"} {
		t.Run(mode, func(t *testing.T) {
			control := nativeA0Control()
			o, p, c, hook := k1Core(t, control)
			row := k1UnitCompleteSteps(t, p, c, hook)
			require.NoError(t, p.NativeWikiNamespaceKBHookExit(hook, row, nil))
			candidate := row
			if mode == "wrong_pointer" {
				candidate = &types.KnowledgeBase{ID: "kb"}
			}
			if mode == "same_pointer_id_drift" {
				row.ID = "foreign"
			}
			err := CheckNativeWikiNamespaceKBResult(o.frame, c.ctx, candidate)
			if mode == "current" {
				require.NoError(t, err)
				require.NoError(t, c.Finish(nil))
				require.NoError(t, o.close(true, nil))
				require.EqualValues(t, 1, control.commits.Load())
			} else {
				require.Error(t, err)
				require.Error(t, c.Finish(err))
				require.Error(t, o.close(true, nil))
				require.Zero(t, control.commits.Load())
				require.EqualValues(t, 1, control.rollbacks.Load())
			}
			require.EqualValues(t, 9, control.queries.Load())
		})
	}
}

type k1OriginalCause struct{ stage string }

func (e *k1OriginalCause) Error() string { return "original K1 " + e.stage }
func TestNativeWikiK1OriginalAndDistinctRollbackCausesRemainDiscoverable(t *testing.T) {
	for _, mode := range []string{"driver", "native_denial"} {
		t.Run(mode, func(t *testing.T) {
			control := nativeA0Control()
			o, p, c, hook := k1Core(t, control)
			original := &k1OriginalCause{mode}
			cleanup := errors.New("distinct original rollback cleanup error")
			control.rollbackErr = cleanup
			var nativeErr error
			if mode == "driver" {
				k1UnitHook(t, p, c, hook)
				require.NoError(t, p.NativeWikiNamespaceKBStepBegin(hook, "kb", types.NativeWikiKBPrivateOwner))
				control.queryErr = original
				rows, err := p.QueryContext(c.ctx, "original failure")
				require.Nil(t, rows)
				nativeErr = err
			} else {
				row := k1UnitCompleteSteps(t, p, c, hook)
				nativeErr = p.NativeWikiNamespaceKBHookExit(hook, row, original)
			}
			finish := c.Finish(nativeErr)
			require.ErrorIs(t, finish, original)
			err := o.close(false, finish)
			require.ErrorIs(t, err, original)
			require.ErrorIs(t, err, cleanup)
			var typed *k1OriginalCause
			require.ErrorAs(t, err, &typed)
			require.Same(t, original, typed)
			require.Zero(t, control.commits.Load())
			require.EqualValues(t, 1, control.rollbacks.Load())
			// Joined text may repeat retained causes; no string/tree normalization.
		})
	}
}

func TestNativeWikiK1MalformedCompletionDoesNotPoisonA0(t *testing.T) {
	control := nativeA0Control()
	o, p, _ := nativeA0Core(t, control)
	nativeA0CoreReady(t, o, p)
	c, err := BeginNativeWikiNamespaceA0FacadeRead(o.frame, o.state.ctx, NativeWikiNamespaceA0Users)
	require.NoError(t, err)
	require.Error(t, p.kbConsume(c, nil, nil))
	require.Error(t, p.NativeWikiNamespaceKBStepEnd(o.frame, "kb", types.NativeWikiKBPrivateOwner, nil))
	require.NoError(t, c.Finish(nil))
	require.NoError(t, o.close(true, nil))
	require.EqualValues(t, 1, control.commits.Load())
	require.Zero(t, control.queries.Load())
}
