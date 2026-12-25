package businessdata

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Deterministic observer-deadline boundary tests. They use only in-memory
// provider state (no MySQL/network connection): control-slot contention is
// simulated by holding controlActive, and a short observeWindow keeps the
// deadline test fast. All paths must remain fail-closed.

func newObservedProviderForBoundary() (*MySQLSessionProvider, SourceEndpoint, SecretMaterial) {
	p := NewMySQLSessionProvider(time.Now)
	ep := SourceEndpoint{
		SourceID: "source-synthetic-1", Generation: 3, Network: "tcp",
		Address: "127.0.0.1:3306", Database: "synth",
	}
	p.mu.Lock()
	p.sources[ep.SourceID] = &mysqlSourceState{activeGen: ep.Generation, endpoint: ep}
	p.mu.Unlock()
	secret := SecretMaterial{Username: "synthetic-ro", Password: "synthetic-pass", Generation: 3}
	return p, ep, secret
}

func boundaryObserver(p *MySQLSessionProvider, secret SecretMaterial, window time.Duration) *MySQLTerminationObserver {
	return &MySQLTerminationObserver{
		Provider:      p,
		Secrets:       StaticSecretProvider{Secrets: map[string]SecretMaterial{"source-synthetic-1": secret}},
		observeWindow: window,
	}
}

// Caller ctx is alive while the single control slot is held beyond the
// internal observer deadline: Observe must return (true, nil) rather than
// SOURCE_UNAVAILABLE so the caller quarantines conservatively.
func TestObserveControlSlotDeadlineBoundaryReturnsActiveNil(t *testing.T) {
	p, ep, secret := newObservedProviderForBoundary()
	p.mu.Lock()
	p.sources[ep.SourceID].controlActive = true // simulate another observer holding slot
	p.mu.Unlock()
	obs := boundaryObserver(p, secret, 25*time.Millisecond)
	start := time.Now()
	active, err := obs.Observe(context.Background(), ep,
		ThreadIdentity{ConnectionID: 77, SourceGeneration: 3})
	if err != nil {
		t.Fatalf("internal deadline boundary returned error: %v (active=%v)", err, active)
	}
	if !active {
		t.Fatal("deadline boundary must return conservative active=true")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("observer boundary took too long: %v", elapsed)
	}
}

// Caller ctx cancellation must still fail closed with an error and active=true
// (never active=false), even while waiting on the internal control slot.
func TestObserveCallerCancelReturnsActiveError(t *testing.T) {
	p, ep, secret := newObservedProviderForBoundary()
	p.mu.Lock()
	p.sources[ep.SourceID].controlActive = true
	p.mu.Unlock()
	obs := boundaryObserver(p, secret, 5*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(15 * time.Millisecond)
		cancel()
	}()
	active, err := obs.Observe(ctx, ep, ThreadIdentity{ConnectionID: 77, SourceGeneration: 3})
	if err == nil {
		t.Fatal("caller cancellation must return an error")
	}
	if !active {
		t.Fatal("caller cancellation must not report inactive")
	}
	if CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("caller cancellation code=%q want SOURCE_UNAVAILABLE", CodeOf(err))
	}
}

// Real non-deadline errors (invalid endpoint/provider closed/secret error)
// must propagate as errors with active=true, never be swallowed as a
// conservative success or reported inactive.
func TestObserveNonDeadlineErrorsFailClosed(t *testing.T) {
	p, ep, secret := newObservedProviderForBoundary()
	obs := boundaryObserver(p, secret, 50*time.Millisecond)

	// Invalid endpoint must error before slot/dial.
	badEP := ep
	badEP.Network = "unix"
	if active, err := obs.Observe(context.Background(), badEP,
		ThreadIdentity{ConnectionID: 77, SourceGeneration: 3}); err == nil || !active {
		t.Fatalf("invalid endpoint active=%v err=%v want active=true + error", active, err)
	}

	// Closed provider is not a deadline; must error with active=true.
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	if active, err := obs.Observe(context.Background(), ep,
		ThreadIdentity{ConnectionID: 77, SourceGeneration: 3}); err == nil || !active {
		t.Fatalf("closed provider active=%v err=%v want active=true + error", active, err)
	}
}

// handleTermination receiving (active=true, nil) from the observer must keep
// the outcome quarantined (never confirmed) and release no capacity.
func TestHandleTerminationActiveNilStaysQuarantined(t *testing.T) {
	x, _, _, _, sess, obs, lease, _ := newTestExecutor()
	obs.active = true
	obs.err = nil
	rr := &releaseRecordingSession{fakeSession: sess}
	thread := ThreadIdentity{ConnectionID: sess.ConnectionID(), SourceGeneration: 3}
	ep := SourceEndpoint{SourceID: "source-synthetic-1", Generation: 3}
	out := x.handleTermination(ep, rr, thread, "11111111-2222-3333-4444-555555555555", CodeTimedOut)
	if out.Confirmed || out.Inactive || !out.Quarantined || !out.Observed {
		t.Fatalf("active=true outcome=%+v want observed+quarantined, not confirmed", out)
	}
	if rr.releases != 0 {
		t.Fatalf("active=true released capacity %d times", rr.releases)
	}
	if len(lease.confirmed) != 0 || len(lease.quarantined) != 1 {
		t.Fatalf("lease confirms=%d quarantines=%d want 0/1", len(lease.confirmed), len(lease.quarantined))
	}
}

// Caller-bounded shorter timeout must never be swallowed into (true, nil):
// with a caller deadline shorter than observeWindow and the control slot
// held, Observe must report active=true plus SOURCE_UNAVAILABLE.
func TestObserveCallerShorterTimeoutReturnsActiveError(t *testing.T) {
	p, ep, secret := newObservedProviderForBoundary()
	p.mu.Lock()
	p.sources[ep.SourceID].controlActive = true
	p.mu.Unlock()
	obs := boundaryObserver(p, secret, 5*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	active, err := obs.Observe(ctx, ep, ThreadIdentity{ConnectionID: 77, SourceGeneration: 3})
	if !active {
		t.Fatalf("caller shorter timeout active=%v err=%v want active=true", active, err)
	}
	if err == nil {
		t.Fatal("caller shorter timeout must not be swallowed as (true, nil)")
	}
	if CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("caller shorter timeout code=%q want SOURCE_UNAVAILABLE", CodeOf(err))
	}
}

// ObserveThread must stay fail-closed SOURCE_UNAVAILABLE when the control
// slot wait ends on deadline, without leaking the internal sentinel error.
func TestObserveThreadControlDeadlineFailsClosed(t *testing.T) {
	p, ep, secret := newObservedProviderForBoundary()
	p.mu.Lock()
	p.sources[ep.SourceID].controlActive = true
	p.mu.Unlock()
	obs := boundaryObserver(p, secret, 5*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	got, err := obs.ObserveThread(ctx, ep, ThreadIdentity{ConnectionID: 77, SourceGeneration: 3})
	if err == nil {
		t.Fatalf("ObserveThread deadline returned nil error (observation=%+v)", got)
	}
	if CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("ObserveThread deadline code=%q want SOURCE_UNAVAILABLE", CodeOf(err))
	}
	if errors.Is(err, errObserverControlDeadline) {
		t.Fatal("ObserveThread leaked internal errObserverControlDeadline sentinel")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("ObserveThread boundary took too long: %v", elapsed)
	}
}

// Observe error paths must never return active=false.
func TestObserveErrorsNeverReportInactive(t *testing.T) {
	p, ep, secret := newObservedProviderForBoundary()
	obs := &MySQLTerminationObserver{
		Provider: p,
		Secrets: StaticSecretProvider{Secrets: map[string]SecretMaterial{
			"source-synthetic-1": {Username: secret.Username, Password: secret.Password, Generation: 4},
		}},
	}
	active, err := obs.Observe(context.Background(), ep,
		ThreadIdentity{ConnectionID: 77, SourceGeneration: 3})
	if active != true || err == nil {
		t.Fatalf("secret mismatch active=%v err=%v want true + error", active, err)
	}
	var nilObserver *MySQLTerminationObserver
	if active, err := nilObserver.Observe(context.Background(), ep,
		ThreadIdentity{ConnectionID: 77, SourceGeneration: 3}); !active || err == nil ||
		CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("nil observer active=%v err=%v want true + SOURCE_UNAVAILABLE", active, err)
	}
}
