package businessdata

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// B2 round-1 hardening tests: mandatory ports/ticket binding, shared absolute
// attempt deadline and pre-dispatch rechecks, transport-close vs permit
// release, rows/setup error state machine, durable termination CAS, and
// source-wide physical connection budget including rotate probes and observer.

func newHardenedExecutor() (
	*Executor,
	*fakeGate,
	*fakeVerifier,
	*fakeSessions,
	*fakeSession,
	*fakeObserver,
	*fakeLease,
	*time.Time,
) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	exec, gate, verifier, sessions, sess, obs, lease, _ := newTestExecutor()
	exec.Now = func() time.Time { return now }
	return exec, gate, verifier, sessions, sess, obs, lease, &now
}

func TestHardeningMissingTerminationPortsDenyBeforeMySQL(t *testing.T) {
	for _, name := range []string{"observer", "lease"} {
		exec, _, _, sessions, _, obs, lease, _ := newHardenedExecutor()
		if name == "observer" {
			exec.Termination = nil
		} else {
			exec.Leases = nil
		}
		res, err := exec.Execute(context.Background(), executorTestRequest(t))
		if res != nil || err == nil || sessions.calls != 0 || obs.calls != 0 {
			t.Fatalf("%s: missing mandatory port must deny with zero MySQL calls: opens=%d obs=%d res=%v err=%v",
				name, sessions.calls, obs.calls, res, err)
		}
		if name == "lease" && len(lease.quarantined) != 0 {
			t.Fatalf("lease missing should not be called")
		}
	}
}

func TestHardeningTicketBindingAndInactiveBeforeFirstSQL(t *testing.T) {
	// Mismatched ticket QueryID must be rejected before any MySQL call.
	exec, gate, _, sessions, _, _, _, _ := newHardenedExecutor()
	gate.ticket = &fakeTicket{id: "99999999-2222-3333-4444-555555555555"}
	res, err := exec.Execute(context.Background(), executorTestRequest(t))
	if res != nil || err == nil || CodeOf(err) != CodeAuditUnavailable || sessions.calls != 0 {
		t.Fatalf("mismatched ticket must deny before SQL: opens=%d err=%v", sessions.calls, err)
	}
	// Inactive ticket must be checked before Open/EXPLAIN.
	exec2, gate2, _, sessions2, sess2, _, _, _ := newHardenedExecutor()
	gate2.ticket = &fakeTicket{
		id:        executorTestRequest(t).QueryID,
		activeErr: NewError(CodeRevokedBeforeReturn),
	}
	res2, err2 := exec2.Execute(context.Background(), executorTestRequest(t))
	if res2 != nil || CodeOf(err2) != CodeRevokedBeforeReturn || sessions2.calls != 0 ||
		sess2.explainCalls != 0 || sess2.querySQL != "" {
		t.Fatalf("inactive ticket dispatched SQL: opens=%d explain=%d query=%q err=%v",
			sessions2.calls, sess2.explainCalls, sess2.querySQL, err2)
	}
}

type deadlineRecordingGate struct {
	ticket      AdmissionTicket
	deadline    time.Time
	hasDeadline bool
}

func (g *deadlineRecordingGate) Admit(ctx context.Context, _ AdmissionRequest) (AdmissionTicket, error) {
	g.deadline, g.hasDeadline = ctx.Deadline()
	return g.ticket, nil
}

func TestHardeningAttemptDeadlineDerivedAndCapped(t *testing.T) {
	exec, _, _, _, _, _, _, _ := newHardenedExecutor()
	rec := &deadlineRecordingGate{ticket: &fakeTicket{id: executorTestRequest(t).QueryID}}
	exec.Admission = rec
	// No parent deadline: derived attempt deadline is now+5s (attempt max).
	before := time.Now()
	if _, err := exec.Execute(context.Background(), executorTestRequest(t)); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !rec.hasDeadline {
		t.Fatalf("admission did not receive derived attempt deadline")
	}
	if rec.deadline.Before(before.Add(4*time.Second)) || rec.deadline.After(time.Now().Add(6*time.Second)) {
		t.Fatalf("no-parent deadline not ~attempt max: %v", rec.deadline.Sub(before))
	}
	// Long parent deadline (1h) must not extend the attempt: deadline stays ~5s.
	rec2 := &deadlineRecordingGate{ticket: &fakeTicket{id: executorTestRequest(t).QueryID}}
	exec.Admission = rec2
	longCtx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	if _, err := exec.Execute(longCtx, executorTestRequest(t)); err != nil {
		t.Fatalf("execute with long parent: %v", err)
	}
	if rec2.deadline.After(time.Now().Add(6 * time.Second)) {
		t.Fatalf("long parent extended attempt deadline: %v", rec2.deadline)
	}
	// Short parent deadline wins.
	rec3 := &deadlineRecordingGate{ticket: &fakeTicket{id: executorTestRequest(t).QueryID}}
	exec.Admission = rec3
	shortCtx, cancel3 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel3()
	parentDeadline, _ := shortCtx.Deadline()
	if _, err := exec.Execute(shortCtx, executorTestRequest(t)); err != nil {
		t.Fatalf("execute with short parent: %v", err)
	}
	if rec3.deadline.After(parentDeadline.Add(time.Millisecond)) {
		t.Fatalf("short parent deadline not honored: %v vs %v", rec3.deadline, parentDeadline)
	}
}

func TestHardeningSlowActiveAfterArmAllowsZeroNewSelect(t *testing.T) {
	exec, _, _, _, sess, _, lease, now := newHardenedExecutor()
	// Active succeeds once, then on the second post-ArmTimeout check the
	// clock jumps to 6s, leaving no time to send business SELECT.
	var calls int32
	exec.Admission = &funcGate{ticket: &funcTicket{
		id: executorTestRequest(t).QueryID,
		active: func() error {
			if atomic.AddInt32(&calls, 1) >= 2 {
				*now = now.Add(6 * time.Second)
			}
			return nil
		},
	}}
	res, err := exec.Execute(context.Background(), executorTestRequest(t))
	if res != nil || CodeOf(err) != CodeTimedOut {
		t.Fatalf("slow Active must yield TIMED_OUT, got %v/%v", res, err)
	}
	if sess.querySQL != "" {
		t.Fatalf("business SELECT dispatched after Active consumed budget: %s", sess.querySQL)
	}
	if len(lease.terminating) == 0 {
		t.Fatalf("termination path not entered")
	}
}

type funcGate struct{ ticket AdmissionTicket }

func (g *funcGate) Admit(context.Context, AdmissionRequest) (AdmissionTicket, error) {
	return g.ticket, nil
}

type funcTicket struct {
	id        string
	onActive  func()
	active    func() error
	completed []string
	mu        sync.Mutex
}

func (t *funcTicket) QueryID() string { return t.id }
func (t *funcTicket) Active(context.Context) error {
	if t.onActive != nil {
		t.onActive()
	}
	if t.active != nil {
		return t.active()
	}
	return nil
}

func (t *funcTicket) Complete(_ context.Context, status string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.completed = append(t.completed, status)
	return nil
}

// releaseRecordingSession records Close (fence) and Release (permit return)
// separately, proving Close never returns capacity.
type releaseRecordingSession struct {
	*fakeSession
	releases int
}

func (s *releaseRecordingSession) Release() error {
	s.releases++
	return nil
}

func TestHardeningTransportCloseDoesNotReleasePermitBeforeEvidence(t *testing.T) {
	exec, _, _, sessions, sess, obs, lease, _ := newHardenedExecutor()
	sess.queryErr = &mysql.MySQLError{Number: 3024, Message: "timeout"}
	rr := &releaseRecordingSession{fakeSession: sess}
	sessions.session = nil
	exec.Sessions = &staticSessions{sess: rr}
	// Observer says still active: must quarantine and not release permit.
	obs.active = true
	res, err := exec.Execute(context.Background(), executorTestRequest(t))
	if res != nil || CodeOf(err) != CodeTimedOut {
		t.Fatalf("expected TIMED_OUT, got %v/%v", res, err)
	}
	if !rr.closed {
		t.Fatalf("transport Close must be called to fence")
	}
	if rr.releases != 0 {
		t.Fatalf("permit released before termination evidence: releases=%d", rr.releases)
	}
	if len(lease.quarantined) != 1 || len(lease.confirmed) != 0 {
		t.Fatalf("expected quarantine without confirm: %+v", lease)
	}

	// Observer says inactive and Confirm succeeds: Release is called once.
	exec2, _, _, _, sess2, obs2, lease2, _ := newHardenedExecutor()
	sess2.queryErr = &mysql.MySQLError{Number: 3024, Message: "timeout"}
	rr2 := &releaseRecordingSession{fakeSession: sess2}
	exec2.Sessions = &staticSessions{sess: rr2}
	obs2.active = false
	if _, err := exec2.Execute(context.Background(), executorTestRequest(t)); CodeOf(err) != CodeTimedOut {
		t.Fatalf("expected TIMED_OUT, got %v", err)
	}
	if rr2.releases != 1 || len(lease2.confirmed) != 1 || len(lease2.quarantined) != 0 {
		t.Fatalf("confirmed termination must release exactly once: releases=%d lease=%+v", rr2.releases, lease2)
	}
}

type staticSessions struct{ sess ExecSession }

func (s *staticSessions) Open(context.Context, SourceEndpoint, SecretMaterial, int) (ExecSession, error) {
	return s.sess, nil
}
func (s *staticSessions) Close() error { return nil }

type failingLease struct {
	fakeLease
	markErr, confirmErr, quarantineErr error
	quarantineCalls                    int
}

func (l *failingLease) MarkTerminating(_ context.Context, queryID string) error {
	if l.markErr != nil {
		return l.markErr
	}
	l.terminating = append(l.terminating, queryID)
	return nil
}

func (l *failingLease) ConfirmTerminated(_ context.Context, _ string, ev TerminationEvidence) error {
	if l.confirmErr != nil {
		return l.confirmErr
	}
	l.confirmed = append(l.confirmed, ev)
	return nil
}

func (l *failingLease) Quarantine(_ context.Context, queryID string, reason string) error {
	l.quarantineCalls++
	if l.quarantineErr != nil {
		return l.quarantineErr
	}
	l.quarantined = append(l.quarantined, queryID+":"+reason)
	return nil
}

type alertRecorder struct {
	mu    sync.Mutex
	codes []Code
	query []string
}

func (a *alertRecorder) Alert(_ context.Context, queryID string, code Code) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.codes = append(a.codes, code)
	a.query = append(a.query, queryID)
}

func TestHardeningDurableTerminationFailuresRetainCapacity(t *testing.T) {
	cases := []struct {
		name      string
		setup     func(*failingLease)
		wantConf  int
		wantQuar  bool
		wantAlert Code
	}{
		{"mark fails", func(l *failingLease) {
			l.markErr = errors.New("mark write failed")
		}, 0, true, CodeAuditUnavailable},
		{"confirm fails", func(l *failingLease) {
			l.confirmErr = errors.New("cas failed")
		}, 0, true, CodeAuditUnavailable},
		{"quarantine fails", func(l *failingLease) {
			l.quarantineErr = errors.New("quarantine write failed")
		}, 0, true, CodeAuditUnavailable},
	}
	for _, tc := range cases {
		exec, _, _, _, sess, obs, _, _ := newHardenedExecutor()
		sess.queryErr = &mysql.MySQLError{Number: 3024}
		obs.active = true // never positively inactive unless overridden below
		fl := &failingLease{}
		tc.setup(fl)
		if tc.name == "confirm fails" {
			obs.active = false // inactive but CAS fails => must quarantine, not confirmed
		}
		exec.Leases = fl
		alerts := &alertRecorder{}
		exec.Alerts = alerts
		rr := &releaseRecordingSession{fakeSession: sess}
		exec.Sessions = &staticSessions{sess: rr}
		res, err := exec.Execute(context.Background(), executorTestRequest(t))
		if res != nil || err == nil {
			t.Fatalf("%s: must fail without result", tc.name)
		}
		if len(fl.confirmed) != tc.wantConf {
			t.Fatalf("%s: confirmed=%d want %d", tc.name, len(fl.confirmed), tc.wantConf)
		}
		if rr.releases != 0 {
			t.Fatalf("%s: capacity released despite failed termination: releases=%d", tc.name, rr.releases)
		}
		if tc.wantQuar && len(fl.quarantined) == 0 && fl.quarantineErr == nil {
			t.Fatalf("%s: quarantine not attempted", tc.name)
		}
		if len(alerts.codes) == 0 {
			t.Fatalf("%s: no fixed-code alert emitted for failed control write", tc.name)
		}
		for _, c := range alerts.codes {
			if !c.Valid() {
				t.Fatalf("%s: invalid alert code %q", tc.name, c)
			}
		}
	}
	// Alerts must not receive SQL/driver text (only fixed code and query id).
	exec, _, _, _, sess, obs, _, _ := newHardenedExecutor()
	sess.queryErr = &mysql.MySQLError{Number: 3024, Message: "secret-value"}
	obs.active = true
	fl := &failingLease{quarantineErr: errors.New("write failed")}
	exec.Leases = fl
	al := &alertRecorder{}
	exec.Alerts = al
	_, err := exec.Execute(context.Background(), executorTestRequest(t))
	if err == nil || err.Error() != "TIMED_OUT" {
		t.Fatalf("external error leaked: %v", err)
	}
	for _, q := range al.query {
		if q != executorTestRequest(t).QueryID {
			t.Fatalf("alert query id mismatch: %q", q)
		}
	}
}

func TestHardeningRowsNextTimeoutAndIOErrorEnterTermination(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code Code
	}{
		{"rows 3024 timeout", &mysql.MySQLError{Number: 3024}, CodeTimedOut},
		{"rows 1205 lock timeout", &mysql.MySQLError{Number: 1205}, CodeTimedOut},
		{"rows 1317 interrupted", &mysql.MySQLError{Number: 1317}, CodeTimedOut},
		{"rows I/O error", errors.New("read tcp broken"), CodeSourceUnavailable},
	} {
		exec, _, _, _, sess, obs, lease, _ := newHardenedExecutor()
		sess.rows = &fakeRowSource{rows: []Row{{int64(1)}}, err: tc.err}
		obs.active = true
		res, err := exec.Execute(context.Background(), executorTestRequest(t))
		if res != nil || CodeOf(err) != tc.code {
			t.Fatalf("%s: got %v/%v want %s", tc.name, res, err, tc.code)
		}
		if obs.calls != 1 || len(lease.terminating) != 1 || len(lease.quarantined) != 1 {
			t.Fatalf("%s: rows error skipped termination machine: obs=%d lease=%+v", tc.name, obs.calls, lease)
		}
		if err.Error() != string(tc.code) {
			t.Fatalf("%s: error text leaked: %q", tc.name, err.Error())
		}
	}
}

func TestHardeningSetupDispatchedOpenErrorRunsTermination(t *testing.T) {
	exec, _, _, _, _, obs, lease, _ := newHardenedExecutor()
	obs.active = true
	holder := &fakeSession{connID: 88}
	hs := &releaseRecordingSession{fakeSession: holder}
	exec.Sessions = &openErrSessions{err: &SessionOpenError{
		Phase: "setup", Thread: ThreadIdentity{ConnectionID: 88, SourceGeneration: 3},
		Dispatched: true, Holder: hs, Code: CodeSourceUnavailable,
	}}
	res, err := exec.Execute(context.Background(), executorTestRequest(t))
	if res != nil || CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("setup dispatched failure: got %v/%v", res, err)
	}
	if !hs.closed || hs.releases != 0 {
		t.Fatalf("setup failure must fence holder and retain capacity: closed=%v releases=%d", hs.closed, hs.releases)
	}
	if obs.calls != 1 || obs.lastConnID != 88 || len(lease.terminating) != 1 || len(lease.quarantined) != 1 {
		t.Fatalf("setup dispatched failure must run termination machine: obs=%d id=%d lease=%+v",
			obs.calls, obs.lastConnID, lease)
	}
	// Dispatched=false failure (validation/dial): no termination, code mapped.
	exec2, _, _, sessions2, _, obs2, lease2, _ := newHardenedExecutor()
	exec2.Sessions = &openErrSessions{err: &SessionOpenError{
		Phase: "dial", Dispatched: false, Code: CodeSourceUnavailable,
	}}
	res2, err2 := exec2.Execute(context.Background(), executorTestRequest(t))
	if res2 != nil || CodeOf(err2) != CodeSourceUnavailable {
		t.Fatalf("dial failure: got %v/%v", res2, err2)
	}
	if obs2.calls != 0 || len(lease2.terminating) != 0 || sessions2.calls != 0 {
		t.Fatalf("non-dispatched open failure must not run termination")
	}
}

type openErrSessions struct{ err error }

func (s *openErrSessions) Open(context.Context, SourceEndpoint, SecretMaterial, int) (ExecSession, error) {
	return nil, s.err
}
func (s *openErrSessions) Close() error { return nil }

func TestHardeningSourceWidePhysicalBudgetAndGenerationCAS(t *testing.T) {
	prov := NewMySQLSessionProvider(nil)
	defer func() { _ = prov.Close() }()
	ep := SourceEndpoint{
		SourceID: "source-synthetic-1", Generation: 3, Network: "tcp",
		Address: "127.0.0.1:3306", Database: "synthetic_db",
	}
	if err := prov.installTestGeneration(ep); err != nil {
		t.Fatalf("seed generation: %v", err)
	}
	// Execution capacity (permits) is 3; physical exec/probe budget is
	// openLimit-controlReserve=4 with 1 reserved for the observer.
	if prov.execOpenCap() != 4 {
		t.Fatalf("exec open cap = %d, want 4 (5 - 1 observer reserve)", prov.execOpenCap())
	}
	// Fill permits; a 4th concurrent open must be refused as concurrency-limited.
	for i := 0; i < DefaultMaxConcurrentQueries; i++ {
		select {
		case prov.permits <- struct{}{}:
		default:
			t.Fatalf("permit %d unexpectedly full", i)
		}
	}
	_, err := prov.Open(context.Background(), ep, SecretMaterial{Username: "u", Password: "p", Generation: 3}, 1000)
	if err == nil {
		t.Fatalf("open above execution permit cap must be refused")
	}
	var soe *SessionOpenError
	if !errors.As(err, &soe) || soe.Dispatched || soe.Code != CodeConcurrencyLimited {
		t.Fatalf("above-cap during-slot failure mismatch: %#v", err)
	}
	// Drain permits.
	for i := 0; i < DefaultMaxConcurrentQueries; i++ {
		<-prov.permits
	}
	// Stale publish: a lower generation cannot overwrite active generation.
	stale := ep
	stale.Generation = 2
	if err := prov.publishGeneration(stale); err == nil {
		t.Fatalf("stale generation publish must fail")
	}
	if st := prov.sources[ep.SourceID]; st == nil || st.activeGen != 3 {
		t.Fatalf("stale publish overwrote active generation")
	}
	// Concurrent probe slots are bounded and count against openLimit.
	if !prov.reserveProbeSlot(ep.SourceID) {
		t.Fatalf("first probe slot should be available")
	}
	if !prov.reserveProbeSlot(ep.SourceID) {
		t.Fatalf("second probe slot should be available")
	}
	if prov.reserveProbeSlot(ep.SourceID) {
		t.Fatalf("third concurrent probe must be refused by probeLimit")
	}
	// With 2 probe slots held (open=2) + 2 exec slots (open=4), a fifth exec
	// slot reaches the exec cap (control reserve remains) and is refused.
	if !prov.reserveExecSlotLocked(prov.sources[ep.SourceID]) {
		t.Fatalf("exec slot 3 should reserve")
	}
	if !prov.reserveExecSlotLocked(prov.sources[ep.SourceID]) {
		t.Fatalf("exec slot 4 should reserve (open=4 cap)")
	}
	if prov.reserveExecSlotLocked(prov.sources[ep.SourceID]) {
		t.Fatalf("exec slot above exec cap must be refused")
	}
	// Observer reservation still fits in the reserved slot (open=5 <= openLimit).
	if !prov.reserveControlLocked(prov.sources[ep.SourceID]) {
		t.Fatalf("observer must fit the reserved control slot within openLimit=5")
	}
	if prov.reserveControlLocked(prov.sources[ep.SourceID]) {
		t.Fatalf("second observer must be refused (single controlled reservation)")
	}
	openPeak, _ := prov.providerPeaks(ep.SourceID)
	if openPeak > DefaultMaxOpenConnections {
		t.Fatalf("physical open peak %d exceeded limit %d", openPeak, DefaultMaxOpenConnections)
	}
	prov.releaseControlSlot(ep.SourceID)
	prov.releaseProbeSlot(ep.SourceID)
	prov.releaseProbeSlot(ep.SourceID)
	prov.releaseOpenSlot(ep.SourceID)
	prov.releaseOpenSlot(ep.SourceID)
	if st := prov.sources[ep.SourceID]; st.open != 0 {
		t.Fatalf("open accounting not balanced: %d", st.open)
	}
}

func TestHardeningReleaseIsIdempotentAndCloseRetainsPermit(t *testing.T) {
	prov := NewMySQLSessionProvider(nil)
	defer func() { _ = prov.Close() }()
	ep := SourceEndpoint{
		SourceID: "source-synthetic-1", Generation: 3, Network: "tcp",
		Address: "127.0.0.1:3306", Database: "synthetic_db",
	}
	if err := prov.installTestGeneration(ep); err != nil {
		t.Fatalf("seed generation: %v", err)
	}
	// Simulate one reserved permit+slot holder session.
	prov.permits <- struct{}{}
	st := prov.sources[ep.SourceID]
	if !prov.reserveExecSlotLocked(st) {
		t.Fatalf("reserve slot")
	}
	sess := &mysqlExecSession{
		provider: prov, endpoint: ep, permitHeld: true,
		pooled: &mysqlPooledConn{generation: 3},
	}
	// Close fences without releasing permit/slot.
	if err := sess.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if len(prov.permits) != 1 || st.open != 1 {
		t.Fatalf("Close released capacity: permits=%d open=%d", len(prov.permits), st.open)
	}
	// Release on an already-fenced session is not a clean finish: it reports
	// error and retains the permit/slot for the confirmed-termination path.
	if err := sess.Release(); err == nil {
		t.Fatalf("Release after Close must report unclean finish")
	}
	if len(prov.permits) != 1 || st.open != 1 {
		t.Fatalf("unclean Release returned capacity: permits=%d open=%d", len(prov.permits), st.open)
	}
	// Confirmed release returns capacity; second is idempotent.
	if err := sess.ReleaseConfirmed(); err != nil {
		t.Fatalf("confirmed release: %v", err)
	}
	if len(prov.permits) != 0 || st.open != 0 {
		t.Fatalf("ReleaseConfirmed did not return capacity: permits=%d open=%d", len(prov.permits), st.open)
	}
	if err := sess.ReleaseConfirmed(); err != nil {
		t.Fatalf("second confirmed release: %v", err)
	}
	if len(prov.permits) != 0 || st.open != 0 {
		t.Fatalf("second ReleaseConfirmed double-freed: permits=%d open=%d", len(prov.permits), st.open)
	}
	// A clean, un-fenced session releases via Release (idempotent).
	prov.permits <- struct{}{}
	if !prov.reserveExecSlotLocked(st) {
		t.Fatalf("reserve clean slot")
	}
	clean := &mysqlExecSession{
		provider: prov, endpoint: ep, permitHeld: true,
		pooled: &mysqlPooledConn{generation: 3},
	}
	if err := clean.Release(); err != nil {
		t.Fatalf("clean release: %v", err)
	}
	// Clean release returns the execution permit while the physical
	// connection moves to the bounded idle pool (still counted in open).
	if len(prov.permits) != 0 || len(st.idle) != 1 || st.open != 1 {
		t.Fatalf("clean Release mismatch: permits=%d idle=%d open=%d", len(prov.permits), len(st.idle), st.open)
	}
	if err := clean.Release(); err != nil {
		t.Fatalf("second clean release: %v", err)
	}
	if len(prov.permits) != 0 || len(st.idle) != 1 {
		t.Fatalf("second clean Release altered pool")
	}
}

func TestHardeningRound2ArmAndUnknownOpenMatrix(t *testing.T) {
	// ArmTimeout/readback consumes 150ms remaining: no SELECT after arm.
	exec, _, _, _, sess, obs, lease, _ := newHardenedExecutor()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	exec.Now = func() time.Time { return now }
	armCalls := 0
	exec.Sessions = &armSessionSessions{inner: &fakeSessions{session: sess}, onArm: func() {
		armCalls++
		if armCalls == 1 {
			now = now.Add(4850 * time.Millisecond)
		}
	}}
	obs.active = true
	res, err := exec.Execute(context.Background(), executorTestRequest(t))
	if res != nil || CodeOf(err) != CodeTimedOut || sess.querySQL != "" {
		t.Fatalf("150ms after arm must not SELECT: res=%v err=%v query=%q", res, err, sess.querySQL)
	}
	if len(lease.terminating) == 0 || len(lease.quarantined) == 0 {
		t.Fatalf("arm-timeout must enter termination/quarantine: %+v", lease)
	}

	// Unknown untyped Open error with zero thread must still mark/quarantine.
	exec2, _, _, _, _, obs2, lease2, _ := newHardenedExecutor()
	exec2.Sessions = &openErrSessions{err: errors.New("synthetic untyped open failure")}
	res2, err2 := exec2.Execute(context.Background(), executorTestRequest(t))
	if res2 != nil || err2 == nil || len(lease2.terminating) != 1 || len(lease2.quarantined) != 1 {
		t.Fatalf("unknown open failure must mark/quarantine: res=%v err=%v obs=%d lease=%+v",
			res2, err2, obs2.calls, lease2)
	}
	if strings.Contains(err2.Error(), "synthetic") {
		t.Fatalf("driver/untyped text leaked: %q", err2.Error())
	}

	// Typed Open error with Dispatched=true and no holder/thread is unknown: quarantine.
	exec3, _, _, _, _, _, lease3, _ := newHardenedExecutor()
	exec3.Sessions = &openErrSessions{err: &SessionOpenError{
		Phase: "setup", Dispatched: true, Code: CodeSourceUnavailable,
	}}
	res3, err3 := exec3.Execute(context.Background(), executorTestRequest(t))
	if res3 != nil || err3 == nil || len(lease3.terminating) != 1 || len(lease3.quarantined) != 1 {
		t.Fatalf("dispatched setup without holder must quarantine: res=%v err=%v lease=%+v", res3, err3, lease3)
	}

	// Trusted not-dispatched Open error: no termination/quarantine.
	exec4, _, _, _, _, obs4, lease4, _ := newHardenedExecutor()
	exec4.Sessions = &openErrSessions{err: &SessionOpenError{
		Phase: "dial", Dispatched: false, Code: CodeSourceUnavailable,
	}}
	res4, err4 := exec4.Execute(context.Background(), executorTestRequest(t))
	if res4 != nil || CodeOf(err4) != CodeSourceUnavailable || obs4.calls != 0 ||
		len(lease4.terminating) != 0 || len(lease4.quarantined) != 0 {
		t.Fatalf("trusted not-dispatched must complete normally: res=%v err=%v obs=%d lease=%+v",
			res4, err4, obs4.calls, lease4)
	}
}

type armSessionSessions struct {
	inner *fakeSessions
	onArm func()
}

func (a *armSessionSessions) Open(
	ctx context.Context,
	ep SourceEndpoint,
	s SecretMaterial,
	ms int,
) (ExecSession, error) {
	sess, err := a.inner.Open(ctx, ep, s, ms)
	if err != nil {
		return nil, err
	}
	fs, ok := sess.(*fakeSession)
	if !ok {
		return sess, nil
	}
	return &armWrappedSession{fakeSession: fs, onArm: a.onArm}, nil
}
func (a *armSessionSessions) Close() error { return nil }

type armWrappedSession struct {
	*fakeSession
	onArm func()
}

func (s *armWrappedSession) ArmTimeout(ctx context.Context, ms int) error {
	if s.onArm != nil {
		s.onArm()
	}
	return s.fakeSession.ArmTimeout(ctx, ms)
}

func TestHardeningRound2CleanupUncertaintyPaths(t *testing.T) {
	// rows.Close fails: Release must return error, fence and retain permit,
	// entering the observer/quarantine state machine.
	prov := NewMySQLSessionProvider(nil)
	defer func() { _ = prov.Close() }()
	ep := SourceEndpoint{
		SourceID: "source-synthetic-1", Generation: 3, Network: "tcp",
		Address: "127.0.0.1:3306", Database: "synthetic_db",
	}
	if err := prov.installTestGeneration(ep); err != nil {
		t.Fatalf("seed: %v", err)
	}
	prov.permits <- struct{}{}
	st := prov.sources[ep.SourceID]
	if !prov.reserveExecSlotLocked(st) {
		t.Fatalf("slot")
	}
	productionSess := &mysqlExecSession{
		provider: prov, endpoint: ep, permitHeld: true,
		pooled: &mysqlPooledConn{generation: 3}, currentRows: nil, tx: nil,
	}
	// Inject a failing tx rollback.
	productionSess.tx = &round2FailTx{}
	if err := productionSess.Release(); err == nil {
		t.Fatalf("Release with rollback failure must return error")
	}
	if len(prov.permits) != 1 || st.open != 1 {
		t.Fatalf("unclean Release returned capacity: permits=%d open=%d", len(prov.permits), st.open)
	}
	// Duplicate Release stays unclean and retains capacity.
	if err := productionSess.Release(); err == nil || len(prov.permits) != 1 {
		t.Fatalf("second unclean Release must still error and retain permit")
	}
	// After confirmed release, capacity is returned and idempotent.
	if err := productionSess.ReleaseConfirmed(); err != nil {
		t.Fatalf("confirmed release: %v", err)
	}
	if len(prov.permits) != 0 || st.open != 0 {
		t.Fatalf("confirmed release did not free capacity: permits=%d open=%d", len(prov.permits), st.open)
	}
	// Canceled lastCtx makes Release unclean even with rollback success.
	prov.permits <- struct{}{}
	if !prov.reserveExecSlotLocked(st) {
		t.Fatalf("slot2")
	}
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	cancelled := &mysqlExecSession{
		provider: prov, endpoint: ep, permitHeld: true,
		pooled: &mysqlPooledConn{generation: 3}, lastCtx: cctx,
	}
	if err := cancelled.Release(); err == nil || len(prov.permits) != 1 || st.open != 1 {
		t.Fatalf("canceled cleanup must retain permit: permits=%d open=%d", len(prov.permits), st.open)
	}
	_ = cancelled.ReleaseConfirmed()
}

type round2FailTx struct{ calls int }

func (t *round2FailTx) Commit() error { return errors.New("commit forbidden") }
func (t *round2FailTx) Rollback() error {
	t.calls++
	return errors.New("synthetic rollback failure")
}
