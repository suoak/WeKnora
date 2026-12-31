package answerwindow

import "context"

// Each cause is owned by one Window and installed at the actual cancellation
// point. Context's first-cause rule prevents a later hard timer from replacing
// an idle cancellation, regardless of when a blocked query finally returns.
type windowDeadlineCause struct {
	window  *Window
	overall bool
}

func (c *windowDeadlineCause) Error() string {
	if c.overall {
		return "ordinary answer overall deadline"
	}
	return "ordinary answer idle deadline"
}

func (*windowDeadlineCause) Unwrap() error { return context.DeadlineExceeded }

// OverallDeadlineCause returns this Window's private winning server cause.
// It is nil after idle expiry, retrieval cancellation, parent cancellation or
// any other winner. A deadline timestamp or diagnostic flag cannot create it.
func (w *Window) OverallDeadlineCause() error {
	if w != nil && w.overallCause != nil && context.Cause(w.ctx) == w.overallCause {
		return w.overallCause
	}
	return nil
}

func (w *Window) answerDeadlineCause() error {
	if !w.answerEnd.IsZero() && w.answerEnd.Before(w.hard) {
		return w.idleCause
	}
	return w.overallCause
}

// CommitFailure linearizes a local terminal decision against Reject. The
// callback must only update local state: no I/O, logging, queue read or wait.
// A refusal recorded before this commit is therefore visible to the caller.
func (w *Window) CommitFailure(commit func(error)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.mergeReadyLocked(w.read)
	commit(w.localLocked(true))
}
