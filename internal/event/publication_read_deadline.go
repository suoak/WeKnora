package event

import (
	"context"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
)

type pendingOverallReadDeadline struct {
	frame *publicationFrame
	cause error
}

func (*pendingOverallReadDeadline) Error() string {
	return "unwritten proof read reached overall deadline"
}

func (e *pendingOverallReadDeadline) Unwrap() []error {
	return []error{context.DeadlineExceeded, e.cause}
}

// BindOverallPublicationReadDeadline is called only for a classified pure
// authorization-read interruption. It adds this frame's independent server
// provenance, never based on a query deadline alone. It grants no publication
// authority and cannot recover an append with an uncertain acknowledgement.
func BindOverallPublicationReadDeadline(ctx context.Context, readErr error, readFinished time.Time) error {
	f, _ := ctx.Value(publicationKey{}).(*publicationFrame)
	if f == nil || !f.phaseOnly || !deadlineReached(f.phase) || !onlyReadContextCauses(readErr) {
		return readErr
	}
	deadline, _ := f.phase.Deadline()
	observed, ok := PublicationReadTime(readErr)
	if !ok || !observed.Equal(readFinished) || readFinished.Before(deadline) || readFinished.After(time.Now()) {
		return readErr
	}
	w := answerwindow.FromContext(f.phase)
	if w == nil || w.CheckLocal() != context.DeadlineExceeded || !w.Locked() {
		return readErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	winner := w.OverallDeadlineCause()
	if f.writing || f.published || winner == nil || context.Cause(f.phase) != winner ||
		!samePublicationRead(readErr, f, winner) {
		return readErr
	}
	for _, root := range []context.Context{f.parent, f.authority} {
		if root.Err() != nil || deadlineReached(root) {
			return readErr
		}
	}
	return &pendingOverallReadDeadline{frame: f, cause: readErr}
}

func onlyReadContextCauses(err error) bool {
	if err == context.Canceled || err == context.DeadlineExceeded {
		return true
	}
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		causes := e.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !onlyReadContextCauses(cause) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		return onlyReadContextCauses(e.Unwrap())
	default:
		return false
	}
}

// IsOverallPublicationReadDeadline accepts only the same still-unwritten
// frame's server-marked read interruption, including a cancelled query under
// the server deadline. Bare, mixed and other-frame errors cannot borrow it.
func IsOverallPublicationReadDeadline(ctx context.Context, err error) bool {
	f, _ := ctx.Value(publicationKey{}).(*publicationFrame)
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.writing && !f.published && onlyOverallReadDeadline(err, f)
}

func onlyOverallReadDeadline(err error, f *publicationFrame) bool {
	if result, ok := err.(*pendingOverallReadDeadline); ok {
		return result.frame == f
	}
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		causes := e.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !onlyOverallReadDeadline(cause, f) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		return onlyOverallReadDeadline(e.Unwrap(), f)
	default:
		return false
	}
}
