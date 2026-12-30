package event

import (
	"context"
	"errors"
	"sync"
	"time"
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

// This result can be minted only by a pending frame's server checkpoint. It
// retains that frame's identity so a query/write cannot borrow another frame's
// timeout provenance. It carries no source, request or authorization identity.
type parentPublicationDeadline struct{ frame *publicationFrame }

func (*parentPublicationDeadline) Error() string { return "pending publication parent deadline" }
func (*parentPublicationDeadline) Unwrap() error { return context.DeadlineExceeded }

// IsParentPublicationDeadline accepts only a same-frame, still-pending server
// parent checkpoint. Mixed, bare query and uncertain write errors are rejected.
func IsParentPublicationDeadline(ctx context.Context, err error) bool {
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
	return onlyParentPublicationDeadline(err, f)
}

func onlyParentPublicationDeadline(err error, frame *publicationFrame) bool {
	if result, ok := err.(*parentPublicationDeadline); ok {
		return result.frame == frame
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !onlyParentPublicationDeadline(cause, frame) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return onlyParentPublicationDeadline(wrapped.Unwrap(), frame)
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

func deadlineReached(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ok && !time.Now().Before(deadline)
}

func (f *publicationFrame) check(ctx context.Context) error {
	for _, root := range []context.Context{f.parent, f.authority} {
		if err := root.Err(); err != nil {
			if err == context.DeadlineExceeded && !f.writing && !f.published {
				return &parentPublicationDeadline{frame: f}
			}
			return err
		}
		if deadlineReached(root) {
			if !f.writing && !f.published {
				return &parentPublicationDeadline{frame: f}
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
