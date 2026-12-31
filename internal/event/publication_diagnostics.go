package event

import (
	"context"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
)

func publicationContextError(err error) string {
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

// PublicationContextDiagnostics reports only relative timing and private frame
// state. It does not classify a query failure or assert unchanged authorization.
func PublicationContextDiagnostics(ctx context.Context, now time.Time) map[string]interface{} {
	fields := make(map[string]interface{})
	if ctx == nil {
		return fields
	}
	phase := ctx
	f, _ := ctx.Value(publicationKey{}).(*publicationFrame)
	if f != nil {
		f.mu.Lock()
		defer f.mu.Unlock()
		phase = f.phase
		fields["synthesis_timer_fired"] = context.Cause(phase) == errSynthesisTimerExpired
		fields["request_context_error"] = publicationContextError(f.parent.Err())
		fields["authority_context_error"] = publicationContextError(f.authority.Err())
		fields["publication_state"] = "pending"
		if f.writing {
			fields["publication_state"] = "write_started"
		}
		if f.published {
			fields["publication_state"] = "published"
		}
	}
	fields["phase_context_error"] = publicationContextError(phase.Err())
	if window := answerwindow.FromContext(phase); window != nil {
		for key, value := range window.DiagnosticFields(now) {
			fields[key] = value
		}
	}
	if deadline, bounded := phase.Deadline(); bounded {
		fields["phase_deadline_remaining_ms"] = deadline.Sub(now).Milliseconds()
		fields["phase_deadline_reached"] = !now.Before(deadline)
	}
	return fields
}
