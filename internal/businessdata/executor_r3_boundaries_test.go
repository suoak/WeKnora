package businessdata

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"
)

func TestProbeTypedNilHolderPublicExecute(t *testing.T) {
	x, gate, _, _, _, obs, lease, _ := newTestExecutor()
	var holder *fakeSession
	x.Sessions = &openErrSessions{err: &SessionOpenError{
		Phase: "setup", Dispatched: true, Holder: holder,
		Thread: ThreadIdentity{ConnectionID: 77, SourceGeneration: 3}, Code: CodeSourceUnavailable,
	}}
	defer func() {
		if p := recover(); p != nil {
			t.Fatalf("Execute panic=%v mark=%d quarantine=%d confirm=%d observer=%d completed=%d",
				p, len(lease.terminating), len(lease.quarantined),
				len(lease.confirmed), obs.calls, len(gate.ticket.completed))
		}
	}()
	_, err := x.Execute(context.Background(), executorTestRequest(t))
	if err == nil || len(lease.terminating) != 1 || len(lease.quarantined) != 1 {
		t.Fatalf("err=%v mark=%d quarantine=%d", err, len(lease.terminating), len(lease.quarantined))
	}
}

func TestProbeZeroConnectionPublicExecute(t *testing.T) {
	x, gate, _, _, sess, obs, lease, _ := newTestExecutor()
	sess.connID = 0
	holder := &releaseRecordingSession{fakeSession: sess}
	x.Sessions = &staticSessions{sess: holder}
	got, err := x.Execute(context.Background(), executorTestRequest(t))
	t.Logf("got=%v err=%v closed=%v releases=%d mark=%d quarantine=%d confirm=%d observer=%d completed=%d",
		got, err, sess.closed, holder.releases, len(lease.terminating),
		len(lease.quarantined), len(lease.confirmed), obs.calls, len(gate.ticket.completed))
	if len(lease.terminating) != 1 || len(lease.quarantined) != 1 {
		t.Fatal("unknown successful Open without thread identity bypasses durable isolation")
	}
}

func TestR3UnusableOpenIsolationMatrix(t *testing.T) {
	for _, shape := range []string{
		"typed-nil-holder", "typed-nil-open", "nil-open", "zero-connection", "negative-connection",
	} {
		for _, control := range []string{"ok", "mark-error", "quarantine-error", "both-errors"} {
			for _, wrapped := range []bool{false, true} {
				t.Run(shape+"/"+control+"/"+strconv.FormatBool(wrapped), func(t *testing.T) {
					x, gate, _, _, sess, obs, _, _ := newTestExecutor()
					lease := &failingLease{}
					if control == "mark-error" || control == "both-errors" {
						lease.markErr = errors.New("private mark detail")
					}
					if control == "quarantine-error" || control == "both-errors" {
						lease.quarantineErr = errors.New("private quarantine detail")
					}
					x.Leases = lease
					alerts := &alertRecorder{}
					x.Alerts = alerts
					holder := &releaseRecordingSession{fakeSession: sess}
					var typedNil *fakeSession
					switch shape {
					case "typed-nil-holder":
						var err error = &SessionOpenError{
							Phase: "setup", Dispatched: true, Holder: typedNil,
							Thread: ThreadIdentity{ConnectionID: 77, SourceGeneration: 3}, Code: CodeSourceUnavailable,
						}
						if wrapped {
							err = fmt.Errorf("private wrapped detail: %w", err)
						}
						x.Sessions = &openErrSessions{err: err}
					case "typed-nil-open":
						x.Sessions = &staticSessions{sess: typedNil}
					case "nil-open":
						x.Sessions = &staticSessions{}
					default:
						sess.connID = 0
						if shape == "negative-connection" {
							sess.connID = -1
						}
						x.Sessions = &staticSessions{sess: holder}
					}
					got, err := x.Execute(context.Background(), executorTestRequest(t))
					if got != nil || err == nil || err.Error() != string(CodeSourceUnavailable) {
						t.Fatalf("got=%v err=%v", got, err)
					}
					if obs.calls != 0 || len(lease.confirmed) != 0 || holder.releases != 0 ||
						lease.quarantineCalls != 1 {
						t.Fatalf("observer=%d confirm=%d release=%d quarantine=%d",
							obs.calls, len(lease.confirmed), holder.releases, lease.quarantineCalls)
					}
					wantMark := 1
					if lease.markErr != nil {
						wantMark = 0
					}
					if len(lease.terminating) != wantMark {
						t.Fatal("unexpected mark result")
					}
					wantComplete := 1
					if lease.quarantineErr != nil {
						wantComplete = 0
					}
					if len(gate.ticket.completed) != wantComplete || len(lease.quarantined) != wantComplete {
						t.Fatalf("completed=%v quarantined=%v", gate.ticket.completed, lease.quarantined)
					}
					if wantComplete == 1 && gate.ticket.completed[0] != TerminalError {
						t.Fatal("audit must record error")
					}
					if len(alerts.codes) == 0 {
						t.Fatal("unknown isolation needs fixed-code alert")
					}
					for _, code := range alerts.codes {
						if !code.Valid() {
							t.Fatal("invalid alert")
						}
					}
					if sess.querySQL != "" || sess.explainCalls != 0 {
						t.Fatal("invalid Open dispatched business work")
					}
					if (shape == "zero-connection" || shape == "negative-connection") && !sess.closed {
						t.Fatal("holder not fenced")
					}
				})
			}
		}
	}
}
