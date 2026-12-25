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

// round1StepTicket advances the shared fake clock on every Active revalidation
// while ticking is enabled, modelling real RPC latency between dispatch gates.
type round1StepTicket struct {
	id        string
	now       *time.Time
	step      time.Duration
	ticking   *bool
	completed []string
}

func (t *round1StepTicket) QueryID() string { return t.id }
func (t *round1StepTicket) Active(context.Context) error {
	if t.ticking == nil || *t.ticking {
		*t.now = (*t.now).Add(t.step)
	}
	return nil
}

func (t *round1StepTicket) Complete(_ context.Context, status string) error {
	t.completed = append(t.completed, status)
	return nil
}

type round1StepArmSession struct {
	*fakeSession
	now  *time.Time
	step time.Duration
}

func (s *round1StepArmSession) ArmTimeout(ctx context.Context, ms int) error {
	*s.now = (*s.now).Add(s.step)
	return s.fakeSession.ArmTimeout(ctx, ms)
}

// Normal ArmTimeout + dispatch revalidation latency (2ms each) must succeed
// while ample budget remains. The re-armed server timeout is conservatively
// tightened so it never exceeds the remaining budget.
func TestReviewRound1ArmNormalRTTWithinBudgetSucceeds(t *testing.T) {
	x, _, _, _, s, _, _, _ := newTestExecutor()
	start := time.Now()
	now := start
	x.Now = func() time.Time { return now }
	ticking := true
	ticket := &round1StepTicket{
		id:      executorTestRequest(t).QueryID,
		now:     &now,
		step:    2 * time.Millisecond,
		ticking: &ticking,
	}
	s.onQuery = func() { ticking = false }
	x.Admission = &funcGate{ticket: ticket}
	x.Sessions = &staticSessions{sess: &round1StepArmSession{
		fakeSession: s, now: &now, step: 2 * time.Millisecond,
	}}
	result, e := x.Execute(context.Background(), executorTestRequest(t))
	if e != nil || result == nil || s.querySQL == "" {
		t.Fatalf("2ms arm/check latency must succeed: result=%v error=%v query=%q arms=%v",
			result != nil, e, s.querySQL, s.armMS)
	}
	if len(s.armMS) == 0 {
		t.Fatal("no ArmTimeout recorded")
	}
	for i := 1; i < len(s.armMS); i++ {
		if s.armMS[i] > s.armMS[i-1] {
			t.Fatalf("server budget widened on re-arm: %v", s.armMS)
		}
	}
	remainingMS := int((start.Add(5 * time.Second).Sub(now)) / time.Millisecond)
	if s.armMS[len(s.armMS)-1] <= 0 || s.armMS[len(s.armMS)-1] > remainingMS {
		t.Fatalf("last armed timeout %d exceeds remaining %dms (arms=%v)",
			s.armMS[len(s.armMS)-1], remainingMS, s.armMS)
	}
}

// PG counterpart of normal arm/dispatch RTT latency: 2ms ArmTimeout plus
// 2ms modelled CheckDispatch time must succeed, never TIMED_OUT.
type round1PGStepSession struct {
	*pgTestSession
	onArm func(ms int)
}

func (s *round1PGStepSession) ArmTimeout(ctx context.Context, ms int) error {
	if s.onArm != nil {
		s.onArm(ms)
	}
	return s.pgTestSession.ArmTimeout(ctx, ms)
}

func TestPG8ExecutorArmNormalRTTWithinBudgetSucceeds(t *testing.T) {
	f, exec, prov, _ := newPGExecutorFixture(t)
	req := pgExecRequest(t, f, "acacacac-1111-1111-1111-111111111111", "evt-pg-arm-rtt")
	start := time.Now()
	now := start
	pendingCheck := false
	exec.Now = func() time.Time {
		if pendingCheck {
			pendingCheck = false
			now = now.Add(2 * time.Millisecond)
		}
		return now
	}
	var arms []int
	prov.override = &round1PGStepSession{
		pgTestSession: &prov.session,
		onArm: func(ms int) {
			arms = append(arms, ms)
			now = now.Add(2 * time.Millisecond)
			pendingCheck = true
		},
	}
	res, err := exec.Execute(context.Background(), req)
	if err != nil || res == nil || res.Status != "succeeded" || prov.session.querySQL == "" {
		t.Fatalf("2ms PG arm/check latency must succeed: res=%v err=%v query=%q arms=%v",
			res, err, prov.session.querySQL, arms)
	}
	if len(arms) == 0 {
		t.Fatal("no PG ArmTimeout recorded")
	}
	for i := 1; i < len(arms); i++ {
		if arms[i] > arms[i-1] {
			t.Fatalf("PG server budget widened on re-arm: %v", arms)
		}
	}
	remainingMS := int(req.Inv.AbsoluteDeadline().Sub(now) / time.Millisecond)
	if arms[len(arms)-1] <= 0 || arms[len(arms)-1] > remainingMS {
		t.Fatalf("PG last armed timeout %d exceeds remaining %dms (arms=%v)",
			arms[len(arms)-1], remainingMS, arms)
	}
}

// PG counterpart of the window counterexample: consuming the budget down to
// 150ms after ArmTimeout must fail with TIMED_OUT and dispatch zero SELECT.
func TestPG8ExecutorArmConsumesRemainingWindow(t *testing.T) {
	f, exec, prov, _ := newPGExecutorFixture(t)
	req := pgExecRequest(t, f, "acacacac-2222-2222-2222-222222222222", "evt-pg-arm-window")
	deadline := req.Inv.AbsoluteDeadline()
	now := time.Now()
	exec.Now = func() time.Time { return now }
	var arms []int
	prov.override = &round1PGStepSession{
		pgTestSession: &prov.session,
		onArm: func(ms int) {
			arms = append(arms, ms)
			now = deadline.Add(-150 * time.Millisecond)
		},
	}
	res, err := exec.Execute(context.Background(), req)
	if res != nil || err == nil || CodeOf(err) != CodeTimedOut {
		t.Fatalf("150ms remaining after arm must TIMED_OUT: res=%v err=%v", res, err)
	}
	if prov.session.querySQL != "" || prov.session.armed {
		t.Fatalf("PG arm window overrun dispatched SQL: query=%q armed=%v",
			prov.session.querySQL, prov.session.armed)
	}
	if len(arms) != 1 {
		t.Fatalf("PG overrun should stop on first arm, arms=%v", arms)
	}
}
