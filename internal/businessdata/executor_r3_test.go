package businessdata

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"
)

func TestFinalArm199200(t *testing.T) {
	for _, ms := range []int{199, 200} {
		t.Run(itoa(ms), func(t *testing.T) {
			x, _, _, _, s, _, _, _ := newTestExecutor()
			start := time.Now()
			now := start
			x.Now = func() time.Time { return now }
			x.Sessions = &armSessionSessions{
				inner: &fakeSessions{session: s},
				onArm: func() { now = start.Add(5*time.Second - time.Duration(ms)*time.Millisecond) },
			}
			got, e := x.Execute(context.Background(), executorTestRequest(t))
			if ms == 199 {
				if got != nil || s.querySQL != "" {
					t.Fatal("199ms dispatched")
				}
			} else {
				if e != nil || got == nil || len(s.armMS) > 3 || s.armMS[len(s.armMS)-1] > 200 {
					t.Fatalf("200ms result error=%v arms=%v", e, s.armMS)
				}
			}
		})
	}
}

func TestFinalMissingHolderCannotConfirm(t *testing.T) {
	x, _, _, _, _, obs, lease, _ := newTestExecutor()
	obs.active = false
	x.Sessions = &openErrSessions{err: &SessionOpenError{
		Phase: "setup", Dispatched: true,
		Thread: ThreadIdentity{ConnectionID: 77, SourceGeneration: 3}, Code: CodeSourceUnavailable,
	}}
	_, err := x.Execute(context.Background(), executorTestRequest(t))
	if err == nil || len(lease.confirmed) > 0 || len(lease.quarantined) == 0 {
		t.Fatalf("missing Holder: err=%v confirms=%d quarantines=%d observer=%d",
			err, len(lease.confirmed), len(lease.quarantined), obs.calls)
	}
}

func TestR3OpenBindingMatrix(t *testing.T) {
	for _, shape := range []string{
		"missing", "zero-thread", "wrong-thread", "wrong-generation", "fence-error",
		"nil-error", "foreign", "not-dispatched", "bound",
	} {
		for _, observer := range []string{"inactive", "active", "error"} {
			for _, control := range []string{"ok", "mark-error", "quarantine-error", "confirm-error"} {
				for _, wrapped := range []bool{false, true} {
					t.Run(shape+"/"+observer+"/"+control+"/wrapped="+strconv.FormatBool(wrapped), func(t *testing.T) {
						x, _, _, _, sess, obs, _, _ := newTestExecutor()
						holder := &releaseRecordingSession{fakeSession: sess}
						thread := ThreadIdentity{ConnectionID: sess.connID, SourceGeneration: 3}
						soe := &SessionOpenError{
							Phase: "setup", Dispatched: true, Holder: holder,
							Thread: thread, Code: CodeSourceUnavailable,
						}
						var openErr error = soe
						switch shape {
						case "missing":
							soe.Holder = nil
						case "zero-thread":
							soe.Thread = ThreadIdentity{}
						case "wrong-thread":
							soe.Thread.ConnectionID++
						case "wrong-generation":
							soe.Thread.SourceGeneration++
						case "fence-error":
							sess.closeErr = errors.New("private driver detail")
						case "nil-error":
							soe.Holder = nil
							openErr = (*SessionOpenError)(nil)
						case "foreign":
							soe.Holder = nil
							openErr = errors.New("private driver detail")
						case "not-dispatched":
							soe = &SessionOpenError{Phase: "dial", Code: CodeSourceUnavailable}
							openErr = soe
						}
						if wrapped {
							openErr = fmt.Errorf("private driver detail: %w", openErr)
						}
						obs.active = observer == "active"
						if observer == "error" {
							obs.err = errors.New("private driver detail")
						}
						lease := &failingLease{}
						switch control {
						case "mark-error":
							lease.markErr = errors.New("private driver detail")
						case "quarantine-error":
							lease.quarantineErr = errors.New("private driver detail")
						case "confirm-error":
							lease.confirmErr = errors.New("private driver detail")
						}
						x.Leases = lease
						x.Sessions = &openErrSessions{err: openErr}
						got, err := x.Execute(context.Background(), executorTestRequest(t))
						if got != nil || err == nil || err.Error() != string(CodeSourceUnavailable) {
							t.Fatalf("result=%v err=%v", got, err)
						}
						wantConfirm := shape == "bound" && observer == "inactive" &&
							control != "mark-error" && control != "confirm-error"
						want := 0
						if wantConfirm {
							want = 1
						}
						if len(lease.confirmed) != want || holder.releases != want {
							t.Fatalf("confirmed=%d releases=%d want=%d", len(lease.confirmed), holder.releases, want)
						}
						if shape == "not-dispatched" {
							if obs.calls != 0 || len(lease.terminating) != 0 || lease.quarantineCalls != 0 {
								t.Fatal("explicit not-dispatched entered termination")
							}
						} else {
							if !wantConfirm && lease.quarantineCalls != 1 {
								t.Fatal("uncertainty must attempt quarantine")
							}
							if shape != "bound" && obs.calls != 0 {
								t.Fatal("unbound holder reached observer")
							}
							if soe.Holder != nil && !sess.closed {
								t.Fatal("holder was not fenced")
							}
						}
					})
				}
			}
		}
	}
}
