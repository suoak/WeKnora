package businessdata

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// Review assertions intentionally fail on contract violations. No network or DB.
func TestIndependentB2MissingTerminationPortsDeny(t *testing.T) {
	for _, name := range []string{"observer", "lease"} {
		t.Run(name, func(t *testing.T) {
			x, _, _, sessions, _, _, _, _ := newTestExecutor()
			if name == "observer" {
				x.Termination = nil
			} else {
				x.Leases = nil
			}
			got, e := x.Execute(context.Background(), executorTestRequest(t))
			if e == nil || got != nil || sessions.calls != 0 {
				t.Fatalf("missing %s still reached MySQL port: opens=%d success=%v error=%v",
					name, sessions.calls, got != nil, e)
			}
		})
	}
}

type independentB2Gate struct {
	ticket      AdmissionTicket
	sawDeadline bool
	deadline    time.Time
}

func (g *independentB2Gate) Admit(ctx context.Context, _ AdmissionRequest) (AdmissionTicket, error) {
	g.deadline, g.sawDeadline = ctx.Deadline()
	return g.ticket, nil
}

func TestIndependentB2SharedDeadlinePropagated(t *testing.T) {
	x, _, _, _, _, _, _, _ := newTestExecutor()
	g := &independentB2Gate{ticket: &fakeTicket{id: executorTestRequest(t).QueryID}}
	x.Admission = g
	_, _ = x.Execute(context.Background(), executorTestRequest(t))
	if !g.sawDeadline {
		t.Fatal("Admission receives Background without attempt deadline; same ctx reaches blocking ports")
	}
}

type independentB2Ticket struct {
	id          string
	onActive    func()
	completions int
}

func (t *independentB2Ticket) QueryID() string { return t.id }
func (t *independentB2Ticket) Active(context.Context) error {
	if t.onActive != nil {
		t.onActive()
	}
	return nil
}
func (t *independentB2Ticket) Complete(context.Context, string) error { t.completions++; return nil }
func TestIndependentB2NoDispatchAfterActiveConsumesBudget(t *testing.T) {
	x, _, _, _, s, _, _, _ := newTestExecutor()
	start := time.Now()
	now := start
	x.Now = func() time.Time { return now }
	ticket := &independentB2Ticket{
		id:       executorTestRequest(t).QueryID,
		onActive: func() { now = start.Add(6 * time.Second) },
	}
	x.Admission = &independentB2Gate{ticket: ticket}
	_, e := x.Execute(context.Background(), executorTestRequest(t))
	if s.querySQL != "" {
		t.Fatalf("business SELECT dispatched after total deadline: final code %v", e)
	}
}

type independentB2FailLease struct{ fakeLease }

func (l *independentB2FailLease) ConfirmTerminated(context.Context, string, TerminationEvidence) error {
	return errors.New("CAS failed")
}

func TestIndependentB2FailedTerminationCASQuarantines(t *testing.T) {
	x, g, _, _, s, _, _, _ := newTestExecutor()
	s.queryErr = &mysql.MySQLError{Number: 3024}
	l := &independentB2FailLease{}
	x.Leases = l
	_, _ = x.Execute(context.Background(), executorTestRequest(t))
	if len(l.quarantined) == 0 {
		t.Fatalf("failed ConfirmTerminated ignored, quarantine absent, Complete=%v", g.ticket.completed)
	}
}

func TestIndependentB2ScanTimeoutRetainsTerminationClass(t *testing.T) {
	x, _, _, _, s, o, l, _ := newTestExecutor()
	s.rows = &fakeRowSource{err: &mysql.MySQLError{Number: 3024}}
	_, e := x.Execute(context.Background(), executorTestRequest(t))
	if CodeOf(e) != CodeTimedOut || o.calls != 1 || len(l.terminating) != 1 {
		t.Fatalf("read timeout loses termination path: code=%v observer=%d marking=%d", e, o.calls, len(l.terminating))
	}
}

type independentB2ClosingSession struct {
	*fakeSession
	production *mysqlExecSession
}

func (s *independentB2ClosingSession) Close() error {
	s.fakeSession.closed = true
	return s.production.Close()
}

type independentB2Sessions struct{ s ExecSession }

func (p independentB2Sessions) Open(context.Context, SourceEndpoint, SecretMaterial, int) (ExecSession, error) {
	return p.s, nil
}
func (p independentB2Sessions) Close() error { return nil }

type independentB2OrderObserver struct {
	provider             *MySQLSessionProvider
	permitsAtObservation int
}

func (o *independentB2OrderObserver) Observe(context.Context, SourceEndpoint, ThreadIdentity) (bool, error) {
	o.permitsAtObservation = len(o.provider.permits)
	return true, nil
}

func TestIndependentB2LeaseNotReturnedBeforeEvidence(t *testing.T) {
	x, _, _, _, s, _, _, _ := newTestExecutor()
	s.queryErr = &mysql.MySQLError{Number: 3024}
	// Use real mysqlExecSession.Close/releaseSession with no physical socket or DB.
	p := NewMySQLSessionProvider(time.Now)
	p.permits <- struct{}{}
	p.sources["source-synthetic-1"] = &mysqlSourceState{activeGen: 3, open: 1}
	ep := SourceEndpoint{SourceID: "source-synthetic-1", Generation: 3}
	production := &mysqlExecSession{provider: p, pooled: &mysqlPooledConn{generation: 3}, endpoint: ep, broken: true}
	x.Sessions = independentB2Sessions{s: &independentB2ClosingSession{fakeSession: s, production: production}}
	o := &independentB2OrderObserver{provider: p}
	x.Termination = o
	_, _ = x.Execute(context.Background(), executorTestRequest(t))
	if o.permitsAtObservation == 0 {
		t.Fatal("real releaseSession returned local permit before observer reported target thread active")
	}
}

func TestIndependentB2InactiveTicketMustNotExplain(t *testing.T) {
	x, g, _, _, s, _, _, _ := newTestExecutor()
	g.ticket = &fakeTicket{id: executorTestRequest(t).QueryID, activeErr: codeError(CodePermissionDenied)}
	_, _ = x.Execute(context.Background(), executorTestRequest(t))
	if s.explainCalls > 0 {
		t.Fatalf("inactive ticket still dispatched EXPLAIN %d time", s.explainCalls)
	}
}

func TestIndependentB2ControlSuccess(t *testing.T) {
	x, _, _, _, _, _, _, _ := newTestExecutor()
	got, e := x.Execute(context.Background(), executorTestRequest(t))
	if e != nil || got == nil {
		t.Fatalf("valid fixture cannot execute: %v", e)
	}
}
