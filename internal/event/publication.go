package event

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
)

// All publication state lives in server-owned contexts. It is never carried
// in Event.Data/Metadata, model output, persisted events or client input.
type (
	publicationKey        struct{}
	publicationCaptureKey struct{}
	answerCommittedKey    struct{}
	publicationParentKey  struct{}
)

// PublicationParent retains the original engine request boundary even when
// the session handler's context has a longer lifetime.
func PublicationParent(ctx, parent context.Context) context.Context {
	return context.WithValue(ctx, publicationParentKey{}, parent)
}

type phasePublicationDeadline struct{}

func (*phasePublicationDeadline) Error() string {
	return "uncommitted source publication phase deadline"
}
func (*phasePublicationDeadline) Unwrap() error { return context.DeadlineExceeded }

type publicationDeadlineOrigin uint8

const (
	publicationParentDeadline publicationDeadlineOrigin = iota
	publicationSynthesisDeadline
)

var errSynthesisTimerExpired = fmt.Errorf("server synthesis publication timer: %w", context.DeadlineExceeded)

// WithSynthesisPublicationDeadline attaches provenance to the admitted server
// synthesis timer. Parent cancellation and the context's deadline are unchanged.
func WithSynthesisPublicationDeadline(ctx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	return context.WithDeadlineCause(ctx, deadline, errSynthesisTimerExpired)
}

// This result is bound to the pending frame that passed through the checkpoint.
// A query/write cannot borrow another frame's timeout provenance.
type pendingPublicationDeadline struct {
	frame  *publicationFrame
	origin publicationDeadlineOrigin
}

func (e *pendingPublicationDeadline) Error() string {
	if e.origin == publicationSynthesisDeadline {
		return "pending evidence publication synthesis deadline"
	}
	return "pending publication parent deadline"
}
func (*pendingPublicationDeadline) Unwrap() error { return context.DeadlineExceeded }

// IsParentPublicationDeadline accepts only a same-frame, still-pending server
// parent checkpoint. Mixed, bare query and uncertain write errors are rejected.
func IsParentPublicationDeadline(ctx context.Context, err error) bool {
	return isPendingPublicationDeadline(ctx, err, publicationParentDeadline)
}

// IsSynthesisEvidenceDeadline accepts only the same pending frame's explicit
// evidence checkpoint. Bare or mixed query errors and writes are excluded.
func IsSynthesisEvidenceDeadline(ctx context.Context, err error) bool {
	return isPendingPublicationDeadline(ctx, err, publicationSynthesisDeadline)
}

func isPendingPublicationDeadline(ctx context.Context, err error, origin publicationDeadlineOrigin) bool {
	if ctx == nil || errors.Is(err, context.Canceled) {
		return false
	}
	f, _ := ctx.Value(publicationKey{}).(*publicationFrame)
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.writing || f.published {
		return false
	}
	return onlyPendingPublicationDeadline(err, f, origin)
}

func onlyPendingPublicationDeadline(err error, frame *publicationFrame, origin publicationDeadlineOrigin) bool {
	if result, ok := err.(*pendingPublicationDeadline); ok {
		return result.frame == frame && result.origin == origin
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !onlyPendingPublicationDeadline(cause, frame, origin) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return onlyPendingPublicationDeadline(wrapped.Unwrap(), frame, origin)
	}
	return false
}

// IsUncommittedPhaseDeadline recognizes only our own pending-frame result.
func IsUncommittedPhaseDeadline(err error) bool {
	if _, ok := err.(*phasePublicationDeadline); ok {
		return true
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !IsUncommittedPhaseDeadline(cause) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return IsUncommittedPhaseDeadline(wrapped.Unwrap())
	}
	return false
}

type publicationFailure struct{ cause error }

func (e *publicationFailure) Error() string { return e.cause.Error() }
func (e *publicationFailure) Unwrap() error { return e.cause }

// IsPublicationFailure reports a synchronous event subscriber's publication failure.
func IsPublicationFailure(err error) bool {
	var target *publicationFailure
	return errors.As(err, &target)
}

type publicationCapture struct {
	mu  sync.Mutex
	err error
}

// CapturePublications creates a fresh result slot for one synchronous round.
func CapturePublications(ctx context.Context) context.Context {
	return context.WithValue(ctx, publicationCaptureKey{}, &publicationCapture{})
}

// HasPublicationCapture reports whether this context captures synchronous publication failures.
func HasPublicationCapture(ctx context.Context) bool {
	_, ok := ctx.Value(publicationCaptureKey{}).(*publicationCapture)
	return ok
}

// PublicationFailure returns the captured publication failure, prioritizing uncertain failures over phase expiry.
func PublicationFailure(ctx context.Context) error {
	c, _ := ctx.Value(publicationCaptureKey{}).(*publicationCapture)
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func recordPublicationFailure(ctx context.Context, err error) {
	c, _ := ctx.Value(publicationCaptureKey{}).(*publicationCapture)
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// A real/uncertain failure must never be replaced by a recoverable phase
	// timeout, including when two synchronous subscribers fail differently.
	if c.err == nil || IsUncommittedPhaseDeadline(c.err) && !IsUncommittedPhaseDeadline(err) {
		c.err = &publicationFailure{cause: err}
	}
}

// AnswerCommitted is used only after final reference authorization and the
// engine state commit. A provider's Done flag cannot create this capability.
func AnswerCommitted(ctx context.Context) context.Context {
	return context.WithValue(ctx, answerCommittedKey{}, true)
}

type publicationValues struct {
	context.Context
	values context.Context
}

func (c publicationValues) Value(key any) any {
	if value := c.values.Value(key); value != nil {
		return value
	}
	return c.Context.Value(key)
}

type publicationFrame struct {
	mu        sync.Mutex
	parent    context.Context
	authority context.Context
	phase     context.Context
	phaseOnly bool
	writing   bool
	published bool
	control   *answerwindow.Proof
}

// PublicationContext binds one frame to its actual operation deadline while
// retaining the handler's authorization root. Only this admitted child
// context can establish phase cancellation; a query error alone cannot.
func PublicationContext(phase, parent context.Context) (context.Context, context.CancelFunc) {
	authority := parent
	if admitted, ok := phase.Value(publicationParentKey{}).(context.Context); ok {
		parent = admitted
	}
	root := publicationValues{Context: parent, values: context.WithoutCancel(phase)}
	deadline, bounded := phase.Deadline()
	parentDeadline, parentBounded := parent.Deadline()
	authorityDeadline, authorityBounded := authority.Deadline()
	committed, _ := phase.Value(answerCommittedKey{}).(bool)
	work := phase
	if committed {
		work = root
	}
	frame := &publicationFrame{
		parent: parent, authority: authority, phase: phase,
		phaseOnly: bounded && !committed && (!parentBounded || deadline.Before(parentDeadline)) &&
			(!authorityBounded || deadline.Before(authorityDeadline)),
	}
	return context.WithValue(work, publicationKey{}, frame), func() {}
}

// CheckPublication is an explicit server-owned pending-frame checkpoint.
// Query errors never create this result: even a bare query deadline remains
// an uncertain authorization failure, not evidence of its cancellation source.
func CheckPublication(ctx context.Context) error {
	f, _ := ctx.Value(publicationKey{}).(*publicationFrame)
	if f == nil {
		return ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.check(ctx)
}

// PreparePublication refreshes control input before the final live permission
// proof. It must never be called between that proof and its source append.
func PreparePublication(ctx context.Context) error {
	committed, _ := ctx.Value(answerCommittedKey{}).(bool)
	if window := answerwindow.FromContext(ctx); window != nil {
		if committed {
			if err := window.CheckLocal(); err != nil {
				return err
			}
		} else {
			proof, err := window.BeginProof()
			if err != nil {
				return err
			}
			if f, _ := ctx.Value(publicationKey{}).(*publicationFrame); f != nil {
				f.mu.Lock()
				f.control = proof
				f.mu.Unlock()
			}
		}
	}
	return CheckPublication(ctx)
}

// NeedsFreshPublicationProof accepts only a still-unsubmitted source frame.
// It never retries a failed authorization or a write with an uncertain result.
func NeedsFreshPublicationProof(ctx context.Context, err error) bool {
	if err != answerwindow.ErrFreshSnapshotRequired {
		return false
	}
	f, _ := ctx.Value(publicationKey{}).(*publicationFrame)
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.writing && !f.published
}

// CheckSynthesisEvidencePublication runs after the evidence provider's live
// checks have succeeded. A failed check returns its own error before reaching
// this checkpoint, even when the synthesis timer has also expired.
func CheckSynthesisEvidencePublication(ctx context.Context) error {
	f, _ := ctx.Value(publicationKey{}).(*publicationFrame)
	if f == nil || !f.phaseOnly || context.Cause(f.phase) != errSynthesisTimerExpired {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.writing || f.published {
		return nil
	}
	for _, root := range []context.Context{f.parent, f.authority} {
		if root.Err() != nil || deadlineReached(root) {
			return f.check(ctx)
		}
	}
	return &pendingPublicationDeadline{frame: f, origin: publicationSynthesisDeadline}
}

func deadlineReached(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ok && !time.Now().Before(deadline)
}

func (f *publicationFrame) check(ctx context.Context) error {
	for _, root := range []context.Context{f.parent, f.authority} {
		if err := root.Err(); err != nil {
			if err == context.DeadlineExceeded && !f.writing && !f.published {
				return &pendingPublicationDeadline{frame: f, origin: publicationParentDeadline}
			}
			return err
		}
		if deadlineReached(root) {
			if !f.writing && !f.published {
				return &pendingPublicationDeadline{frame: f, origin: publicationParentDeadline}
			}
			return context.DeadlineExceeded
		}
	}
	if f.phase.Err() == context.Canceled {
		return context.Canceled
	}
	if !f.writing && !f.published && f.phaseOnly && deadlineReached(f.phase) {
		return &phasePublicationDeadline{}
	}
	return ctx.Err()
}

// CommitPublication is the source-frame boundary after every live check.
// Once an append starts, failure is uncertain and cannot be recovered as an
// unsubmitted timeout. A successful append remains published if time expires
// while its acknowledgement is returning.
func CommitPublication(ctx context.Context, appendFrame func() error) error {
	committed, _ := ctx.Value(answerCommittedKey{}).(bool)
	if window := answerwindow.FromContext(ctx); window != nil {
		f, _ := ctx.Value(publicationKey{}).(*publicationFrame)
		var proof *answerwindow.Proof
		if f != nil {
			f.mu.Lock()
			proof = f.control
			f.mu.Unlock()
		}
		check := window.CheckLocal
		if !committed && proof != nil {
			check = proof.CheckLocal
		}
		if err := check(); err != nil {
			return err
		}
	}
	f, _ := ctx.Value(publicationKey{}).(*publicationFrame)
	if f == nil {
		return appendFrame()
	}
	f.mu.Lock()
	if err := f.check(ctx); err != nil {
		f.mu.Unlock()
		return err
	}
	f.writing = true
	f.mu.Unlock()
	err := appendFrame()
	f.mu.Lock()
	f.published = err == nil
	f.mu.Unlock()
	return err
}
