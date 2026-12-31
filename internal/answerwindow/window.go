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

// ErrFreshSnapshotRequired requests another strict snapshot and a fresh proof,
// only before a source write. It does not reject or cancel a qualified stream.
var ErrFreshSnapshotRequired = errors.New("same-stream answer needs a fresh snapshot and proof")

type snapshotRead struct {
	done     chan struct{}
	ctx      context.Context
	cancel   context.CancelFunc
	started  time.Time
	finished time.Time
	pending  bool
	err      error
	applied  bool // Protected by Window.mu; result fields are read only after done.
}

// Proof binds one successful strict snapshot to the authorization that follows
// it. Another frame or the timer cannot replace this proof's snapshot time.
type Proof struct {
	window   *Window
	snapshot time.Time
}

// CheckLocal validates this exact proof without I/O after live authorization.
func (p *Proof) CheckLocal() error {
	w := p.window
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.localLocked(false); err != nil {
		return err
	}
	if !time.Now().Before(w.cutoff) && p.snapshot.Before(w.cutoff) {
		return ErrFreshSnapshotRequired
	}
	return nil
}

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
	lastBody  time.Time
	answerEnd time.Time
	err       error
	timer     *time.Timer
	answer    *time.Timer
	read      *snapshotRead
	confirmed time.Time
	reserved  atomic.Int64
	invalid   atomic.Bool

	overallCause *windowDeadlineCause
	idleCause    *windowDeadlineCause

	// Diagnostic observations only; none participates in admission or errors.
	cutoffFired atomic.Bool
	answerFired atomic.Bool
	closed      atomic.Bool
}

// New keeps the original request's cancellation and values, with a fixed hard
// deadline. Call Close on every exit. An unsupported snapshot is handled by the
// caller retaining the old retrieval context instead of constructing a Window.
func New(parent, values context.Context, cutoff, hard time.Time, budget time.Duration,
	eligible bool, peek func(context.Context) (bool, error),
) (context.Context, *Window) {
	w := &Window{parent: parent, cutoff: cutoff, hard: hard, budget: budget, eligible: eligible, peek: peek}
	w.overallCause = &windowDeadlineCause{window: w, overall: true}
	w.idleCause = &windowDeadlineCause{window: w}
	base, hardCancel := context.WithDeadlineCause(valuesContext{Context: parent, values: values}, hard, w.overallCause)
	if deadline, ok := base.Deadline(); ok {
		hard = deadline
	}
	ctx, cancel := context.WithCancelCause(base)
	w.hard, w.cancel, w.stopHard = hard, cancel, hardCancel
	w.ctx = context.WithValue(ctx, contextKey{}, w)
	w.timer = time.AfterFunc(time.Until(cutoff), func() {
		w.cutoffFired.Store(true)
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
	_, err := w.BeginProof()
	return err
}

// BeginProof returns a snapshot bound to the live authorization about to run.
func (w *Window) BeginProof() (*Proof, error) {
	for {
		read, err := w.checkSnapshot()
		if err == ErrFreshSnapshotRequired {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !time.Now().Before(w.cutoff) && read.finished.Before(w.cutoff) {
			continue
		}
		return &Proof{window: w, snapshot: read.finished}, nil
	}
}

func (w *Window) checkSnapshot() (*snapshotRead, error) {
	w.mu.Lock()
	w.mergeReadyLocked(w.read)
	if err := w.localLocked(false); err != nil {
		w.mu.Unlock()
		return nil, err
	}
	read := w.read
	if read == nil || (read.applied && snapshotFinished(read)) {
		deadline := w.cutoff
		if w.locked {
			deadline = w.answerEnd
		}
		ctx, cancel := context.WithDeadline(w.ctx, deadline)
		read = &snapshotRead{done: make(chan struct{}), ctx: ctx, cancel: cancel, started: time.Now()}
		w.read = read
		// Exactly one in-flight read per window. A canceled caller never starts
		// another request behind a backend that ignores ctx; its late result is
		// drained by this worker and cannot restore a rejected window.
		go func(job *snapshotRead) {
			pending, err := w.peek(ctx)
			finished := time.Now()
			w.mu.Lock()
			job.pending, job.err, job.finished = pending, err, finished
			close(job.done)
			w.mergeReadyLocked(job)
			w.mu.Unlock()
			cancel()
		}(read)
	}
	w.mu.Unlock()

	select {
	case <-read.done:
	default:
		select {
		case <-read.done:
		case <-w.ctx.Done():
			return read, w.snapshotCanceled(read)
		case <-read.ctx.Done():
			return read, w.snapshotCanceled(read)
		}
	}

	return read, w.applySnapshot(read)
}

func (w *Window) applySnapshot(read *snapshotRead) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return w.err
	}
	w.mergeReadyLocked(read)
	return w.localLocked(true)
}

func (w *Window) mergeReadyLocked(read *snapshotRead) {
	if read == nil || w.err != nil || !snapshotFinished(read) {
		return
	}
	if !read.applied {
		read.applied = true
		if read.pending || read.err != nil || (read.started.Before(w.cutoff) && !read.finished.Before(w.cutoff)) {
			w.pending = true
			w.withdrawn = true
			w.invalid.Store(true)
		} else if !w.invalid.Load() && read.finished.After(w.confirmed) {
			w.confirmed = read.finished
		}
	}
}

func snapshotFinished(read *snapshotRead) bool {
	select {
	case <-read.done:
		return true
	default:
		return false
	}
}

func (w *Window) snapshotCanceled(read *snapshotRead) error {
	if snapshotFinished(read) {
		return w.applySnapshot(read)
	}
	read.cancel()
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.localLocked(false); err != nil {
		return err
	}
	return w.failLocked(ErrPendingInput)
}

// CheckLocal makes only an in-memory decision after the final live proof. It
// never reads a queue or waits for an in-flight snapshot.
func (w *Window) CheckLocal() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.mergeReadyLocked(w.read)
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
		w.cancel(w.answerDeadlineCause())
		return w.failLocked(context.DeadlineExceeded)
	}
	if !now.Before(w.cutoff) {
		if w.pending {
			return w.failLocked(ErrPendingInput)
		}
		if !w.locked && w.read != nil && !snapshotFinished(w.read) {
			return w.failLocked(ErrPendingInput)
		}
		if w.withdrawn || w.first.IsZero() || !w.eligible || !w.answerEnd.After(w.cutoff) || w.confirmed.IsZero() {
			return w.failLocked(context.DeadlineExceeded)
		}
		w.locked = true
		if requireConfirmation && w.confirmed.Before(w.cutoff) {
			return ErrFreshSnapshotRequired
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

// AuthorizedBody observes a new nonempty body only after its synchronous write
// and full live authorization succeed. The first candidate retains its original
// time, including proof/write latency. Later successful bodies advance an idle
// bound from their own candidate times, always within the original hard bound.
// Duplicate candidates, expired windows and unsuccessful writes cannot renew it.
func (w *Window) AuthorizedBody(firstAt time.Time) error {
	if err := w.Check(); err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now()
	if w.withdrawn || w.invalid.Load() || !w.eligible {
		return nil
	}
	// Check again under the same lock used by the timer. A queued callback
	// cannot kill a renewed window, and a delayed write cannot revive expiry.
	if err := w.localLocked(false); err != nil {
		return err
	}
	if w.first.IsZero() {
		if !now.Before(w.cutoff) {
			return nil
		}
		if firstAt.After(now) || !firstAt.Before(w.cutoff) {
			w.withdrawn = true
			w.invalid.Store(true)
			return nil
		}
		w.first = firstAt
	} else if firstAt.After(now) || !firstAt.After(w.lastBody) {
		return nil
	}
	end := firstAt.Add(w.budget)
	if w.hard.Before(end) {
		end = w.hard
	}
	if !end.After(w.cutoff) {
		w.withdrawn = true
		w.invalid.Store(true)
		return nil
	}
	w.lastBody = firstAt
	if !end.After(w.answerEnd) {
		return nil
	}
	w.answerEnd = end
	w.reserved.Store(end.UnixNano())
	if w.answer != nil {
		w.answer.Stop()
	}
	// This cancellation also interrupts a blocked snapshot/query. The timer
	// arbitrates only local state; no queue I/O holds the controller mutex.
	w.answer = time.AfterFunc(time.Until(end), w.expireAnswer)
	return nil
}

func (w *Window) expireAnswer() {
	w.answerFired.Store(true)
	w.mu.Lock()
	defer w.mu.Unlock()
	// Stop can lose to a callback already scheduled by the runtime. Arbitrate
	// against the latest absolute bound, rather than that callback's old time.
	if !w.answerEnd.IsZero() && !time.Now().Before(w.answerEnd) {
		w.cancel(w.answerDeadlineCause())
	}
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
	w.closed.Store(true)
	w.cancel(context.Canceled)
	w.stopHard()
	w.mu.Lock()
	defer w.mu.Unlock()
	w.timer.Stop()
	if w.answer != nil {
		w.answer.Stop()
	}
	if w.read != nil {
		w.read.cancel()
	}
}
