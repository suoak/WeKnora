package answerwindow

import (
	"context"
	"errors"
	"time"
)

func diagnosticCause(err error) string {
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	default:
		return "other"
	}
}

// DiagnosticFields samples only this window's local state. Timer observations
// are not proof of which concurrent caller canceled first. Context cause is
// sampled separately, without error text, and never reclassifies a denial.
// Remaining times describe independent bounds, not a mutable ctx.Deadline.
func (w *Window) DiagnosticFields(now time.Time) map[string]interface{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	fields := map[string]interface{}{
		"answer_window_context_cause":         diagnosticCause(context.Cause(w.ctx)),
		"answer_window_parent_cause":          diagnosticCause(context.Cause(w.parent)),
		"answer_window_cutoff_remaining_ms":   w.cutoff.Sub(now).Milliseconds(),
		"answer_window_hard_remaining_ms":     w.hard.Sub(now).Milliseconds(),
		"answer_window_candidate":             !w.first.IsZero(),
		"answer_window_locked":                w.locked,
		"answer_window_withdrawn":             w.withdrawn,
		"answer_window_rejection_seen":        w.rejected,
		"answer_window_pending":               w.pending,
		"answer_window_cutoff_timer_observed": w.cutoffFired.Load(),
		"answer_window_answer_timer_observed": w.answerFired.Load(),
		"answer_window_close_observed":        w.closed.Load(),
		"answer_window_first_age_ms":          int64(-1),
		"answer_window_last_body_age_ms":      int64(-1),
		"answer_window_remaining_ms":          int64(-1),
	}
	if !w.first.IsZero() {
		fields["answer_window_first_age_ms"] = now.Sub(w.first).Milliseconds()
	}
	if !w.lastBody.IsZero() {
		fields["answer_window_last_body_age_ms"] = now.Sub(w.lastBody).Milliseconds()
	}
	if !w.answerEnd.IsZero() {
		fields["answer_window_remaining_ms"] = w.answerEnd.Sub(now).Milliseconds()
	}
	return fields
}
