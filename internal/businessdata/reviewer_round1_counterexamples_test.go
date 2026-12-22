package businessdata

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Counterexamples from the independent round-1 re-review on head 092837cd,
// kept as formal regression tests: slow ArmTimeout consuming the remaining
// window, cleanup (rollback) failure during Release, and unknown untyped Open
// failure without Dispatched=false proof.

type round1ArmSession struct {
	*fakeSession
	onArm func()
}

func (s *round1ArmSession) ArmTimeout(ctx context.Context, ms int) error {
	if s.onArm != nil {
		s.onArm()
	}
	return s.fakeSession.ArmTimeout(ctx, ms)
}

func TestReviewRound1ArmConsumesRemainingWindow(t *testing.T) {
	x, _, _, _, s, _, _, _ := newTestExecutor()
	start := time.Now()
	now := start
	x.Now = func() time.Time { return now }
	x.Sessions = &staticSessions{sess: &round1ArmSession{
		fakeSession: s,
		onArm:       func() { now = start.Add(4850 * time.Millisecond) },
	}}
	result, e := x.Execute(context.Background(), executorTestRequest(t))
	if s.querySQL != "" {
		t.Fatalf("SELECT dispatched with 150ms remaining after ArmTimeout; "+
			"result=%v error=%v armed=%v", result != nil, e, s.armMS)
	}
	if e == nil || CodeOf(e) != CodeTimedOut {
		t.Fatalf("slow arm must yield TIMED_OUT, got %v", e)
	}
}

type round1FailTx struct{ calls int }

func (t *round1FailTx) Commit() error { return errors.New("synthetic commit forbidden") }
func (t *round1FailTx) Rollback() error {
	t.calls++
	return errors.New("synthetic rollback transport error")
}

type round1ReleaseSession struct {
	*fakeSession
	production *mysqlExecSession
}

func (s *round1ReleaseSession) Release() error { return s.production.Release() }
func (s *round1ReleaseSession) Close() error {
	s.closed = true
	return s.production.Close()
}

func TestReviewRound1CleanupFailureRetainsPermit(t *testing.T) {
	x, _, _, _, s, o, l, _ := newTestExecutor()
	p := NewMySQLSessionProvider(time.Now)
	defer func() { _ = p.Close() }()
	p.permits <- struct{}{}
	p.sources["source-synthetic-1"] = &mysqlSourceState{activeGen: 3, open: 1}
	tx := &round1FailTx{}
	productionSess := &mysqlExecSession{
		provider:   p,
		endpoint:   SourceEndpoint{SourceID: "source-synthetic-1", Generation: 3},
		pooled:     &mysqlPooledConn{generation: 3},
		permitHeld: true, tx: tx, lastCtx: context.Background(),
	}
	x.Sessions = &staticSessions{sess: &round1ReleaseSession{fakeSession: s, production: productionSess}}
	o.active = true
	result, e := x.Execute(context.Background(), executorTestRequest(t))
	if result != nil || e == nil || len(p.permits) == 0 || o.calls == 0 || len(l.quarantined) == 0 {
		t.Fatalf("rollback failure treated clean: rollback=%d success=%v error=%v permits=%d "+
			"observer=%d quarantine=%d",
			tx.calls, result != nil, e, len(p.permits), o.calls, len(l.quarantined))
	}
}

func TestReviewRound1UnknownOpenFailureQuarantines(t *testing.T) {
	x, _, _, _, _, o, l, _ := newTestExecutor()
	// No Dispatched=false proof: this provider may have failed after setup SQL.
	x.Sessions = &openErrSessions{err: errors.New("synthetic untyped setup failure")}
	_, e := x.Execute(context.Background(), executorTestRequest(t))
	if e == nil || len(l.terminating) == 0 || len(l.quarantined) == 0 {
		t.Fatalf("unknown Open dispatch state bypassed termination: error=%v observer=%d "+
			"mark=%d quarantine=%d", e, o.calls, len(l.terminating), len(l.quarantined))
	}
}
