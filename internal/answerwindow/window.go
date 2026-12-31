// Package answerwindow owns a server-only, same-provider-stream phase boundary.
// It grants no authorization and never replaces a live evidence check.
package answerwindow

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// ErrPendingInput prevents committing an answer over pending or uncertain input.
var ErrPendingInput = errors.New("same-stream answer has pending or uncertain input")

// ErrLateTool rejects tool requests after the answer window has locked.
var ErrLateTool = errors.New("same-stream answer requested tools after retrieval ended")

type contextKey struct{}

type valuesContext struct {
	context.Context
	values context.Context
}

func (c valuesContext) Value(key any) any { return c.values.Value(key) }

// Window holds only this round's timer and qualification, never source proofs.
// The context always exposes its fixed, honest overall/parent hard deadline.
// Retrieval expiry and the shorter answer bound cancel it independently.
type Window struct {
	mu        sync.Mutex
	ctx       context.Context
	parent    context.Context
	cancel    context.CancelCauseFunc
	stopHard  context.CancelFunc
	cutoff    time.Time
	hard      time.Time
	budget    time.Duration
	peek      func(context.Context) (bool, error)
	eligible  bool
	withdrawn bool
	pending   bool
	locked    bool
	rejected  bool
	first     time.Time
	answerEnd time.Time
	err       error
	timer     *time.Timer
	answer    *time.Timer
	inflight  int
	confirmed time.Time
	reserved  atomic.Int64
	invalid   atomic.Bool
}

// New keeps the original request's cancellation and values, with a fixed hard
// deadline. Call Close on every exit. An unsupported snapshot is handled by the
// caller retaining the old retrieval context instead of constructing a Window.
func New(parent, values context.Context, cutoff, hard time.Time, budget time.Duration,
	eligible bool, peek func(context.Context) (bool, error),
) (context.Context, *Window) {
	base, hardCancel := context.WithDeadline(valuesContext{Context: parent, values: values}, hard)
	if deadline, ok := base.Deadline(); ok {
		hard = deadline
	}
	ctx, cancel := context.WithCancelCause(base)
	w := &Window{
		parent: parent, cutoff: cutoff, hard: hard, budget: budget, eligible: eligible, peek: peek,
		cancel: cancel, stopHard: hardCancel,
	}
	w.ctx = context.WithValue(ctx, contextKey{}, w)
	w.timer = time.AfterFunc(time.Until(cutoff), func() {
		// Stop an unqualified provider and its pending snapshot at retrieval
		// expiry. No lock may keep either caller alive past that boundary.
		if w.reserved.Load() <= cutoff.UnixNano() || w.invalid.Load() {
			w.cancel(context.DeadlineExceeded)
		}
		_ = w.Check()
	})
	return w.ctx, w
}

// FromContext returns the optional server-owned controller for this stream.
func FromContext(ctx context.Context) *Window {
	w, _ := ctx.Value(contextKey{}).(*Window)
	return w
}

// CheckContext checks the optional controller; ordinary contexts are unchanged.
func CheckContext(ctx context.Context) error {
	if w := FromContext(ctx); w != nil {
		return w.Check()
	}
	return nil
}

// Check refreshes the strict queue snapshot before live authorization. No state
// mutex is held during I/O. Until promotion its read has the retrieval deadline,
// so cancellation bounds the caller as well as the provider. A promoted stream
// must confirm a fresh snapshot before any post-cutoff publication can commit.
func (w *Window) Check() error {
	w.mu.Lock()
	if err := w.localLocked(false); err != nil {
		w.mu.Unlock()
		return err
	}
	started := time.Now()
	deadline := w.cutoff
	if w.locked {
		deadline = w.answerEnd
	}
	w.inflight++
	w.mu.Unlock()

	snapshot, stop := context.WithDeadline(w.ctx, deadline)
	pending, readErr := w.peek(snapshot)
	stop()

	w.mu.Lock()
	defer w.mu.Unlock()
	w.inflight--
	if w.err != nil {
		return w.err
	}
	now := time.Now()
	if pending || readErr != nil || (started.Before(w.cutoff) && !now.Before(w.cutoff)) {
		w.pending = true
		w.withdrawn = true
		w.invalid.Store(true)
	} else if !w.invalid.Load() {
		w.confirmed = now
	}
	return w.localLocked(true)
}

// CheckLocal makes only an in-memory decision after the final live proof. It
// never reads a queue or waits for an in-flight snapshot.
func (w *Window) CheckLocal() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.localLocked(true)
}

func (w *Window) localLocked(requireConfirmation bool) error {
	if w.err != nil {
		return w.err
	}
	if err := w.parent.Err(); err != nil {
		return w.failLocked(err)
	}
	if w.invalid.Load() {
		w.withdrawn = true
	}
	now := time.Now()
	if !now.Before(w.hard) || (!w.answerEnd.IsZero() && !now.Before(w.answerEnd)) {
		return w.failLocked(context.DeadlineExceeded)
	}
	if !now.Before(w.cutoff) {
		if w.pending {
			return w.failLocked(ErrPendingInput)
		}
		if !w.locked && w.inflight > 0 {
			return w.failLocked(ErrPendingInput)
		}
		if w.withdrawn || w.first.IsZero() || !w.eligible || !w.answerEnd.After(w.cutoff) || w.confirmed.IsZero() {
			return w.failLocked(context.DeadlineExceeded)
		}
		w.locked = true
		if requireConfirmation && w.confirmed.Before(w.cutoff) {
			return w.failLocked(ErrPendingInput)
		}
	}
	if w.ctx.Err() != nil {
		return w.failLocked(context.Cause(w.ctx))
	}
	return nil
}

func (w *Window) failLocked(err error) error {
	if w.err == nil {
		w.err = err
	}
	w.cancel(w.err)
	return w.err
}

// AuthorizedBody reserves only the first nonempty body after its synchronous
// publication and full live authorization succeeded. It does not lock early.
func (w *Window) AuthorizedBody(firstAt time.Time) error {
	if err := w.Check(); err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now()
	if !now.Before(w.cutoff) || !w.first.IsZero() || w.withdrawn || w.invalid.Load() || !w.eligible {
		return nil
	}
	if firstAt.After(now) || !firstAt.Before(w.cutoff) {
		w.withdrawn = true
		w.invalid.Store(true)
		return nil
	}
	w.first = firstAt
	end := firstAt.Add(w.budget)
	if w.hard.Before(end) {
		end = w.hard
	}
	if !end.After(w.cutoff) {
		w.withdrawn = true
		w.invalid.Store(true)
		return nil
	}
	w.answerEnd = end
	w.reserved.Store(end.UnixNano())
	// This independent cancellation also interrupts a blocked snapshot/query;
	// it cannot be delayed by the controller mutex or snapshot completion.
	w.answer = time.AfterFunc(time.Until(end), func() { w.cancel(context.DeadlineExceeded) })
	return nil
}

// Tools revokes a provisional candidate before the cutoff, or rejects tools
// after it. Call at raw receipt before a guard's potentially slow validation.
func (w *Window) Tools() error {
	receivedAt := time.Now()
	if receivedAt.Before(w.cutoff) {
		// Record raw receipt before contending with a synchronous snapshot.
		w.invalid.Store(true)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return w.err
	}
	if err := w.parent.Err(); err != nil {
		return w.failLocked(err)
	}
	if !receivedAt.Before(w.cutoff) {
		return w.failLocked(ErrLateTool)
	}
	w.withdrawn = true
	w.invalid.Store(true)
	return nil
}

// Withdraw prevents a stream failure or incomplete result from reserving time.
func (w *Window) Withdraw() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !time.Now().Before(w.cutoff) && w.eligible && !w.withdrawn && !w.first.IsZero() {
		w.locked = true // A late failure still consumes the same stream's sole opportunity.
	}
	w.withdrawn = true
	w.invalid.Store(true)
}

// NoFurtherRequests disallows retry, tool execution or another synthesis after
// a locked window or pending-input failure. It never admits any operation.
func (w *Window) NoFurtherRequests() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	mature := !time.Now().Before(w.cutoff) && w.eligible && !w.withdrawn && !w.first.IsZero()
	return w.locked || mature || w.rejected || errors.Is(w.err, ErrPendingInput) || errors.Is(w.err, ErrLateTool)
}

// Reject retains real failures, including a denial mixed with a timer error.
// No context expiry can replace a failure already observed by a live guard.
func (w *Window) Reject(err error) {
	if err == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.err = errors.Join(w.err, err)
	w.rejected = true
	w.cancel(w.err)
}

// Locked reports whether the sole answer opportunity was consumed at cutoff.
func (w *Window) Locked() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.locked
}

// Close releases all per-round timers and cancels its provider context.
func (w *Window) Close() {
	w.cancel(context.Canceled)
	w.stopHard()
	w.mu.Lock()
	defer w.mu.Unlock()
	w.timer.Stop()
	if w.answer != nil {
		w.answer.Stop()
	}
}
