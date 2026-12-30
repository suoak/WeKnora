package agent

import (
	"context"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/common"
	"github.com/Tencent/WeKnora/internal/event"
)

func logSynthesisBudget(action string, fields map[string]interface{}) {
	// Budget fields are server-built; request logger fields are not part of
	// this diagnostic and may contain externally supplied identifiers/content.
	common.PipelineInfo(context.Background(), "Agent", action, fields)
}

// synthesisBudgetEndFields keeps the returned-error flags separate from the
// observed effective deadline. Cancellation/sealing can change the former;
// elapsed time alone cannot establish an authorization failure's provenance.
func synthesisBudgetEndFields(
	phase, parent context.Context, fields map[string]interface{}, retErr error, started, ended time.Time,
) {
	fields["duration_ms"] = ended.Sub(started).Milliseconds()
	fields["deadline_exceeded"] = errors.Is(retErr, context.DeadlineExceeded)
	fields["cancelled"] = errors.Is(retErr, context.Canceled)
	for key, value := range event.PublicationContextDiagnostics(phase, ended) {
		fields[key] = value
	}
	if deadline, bounded := phase.Deadline(); bounded {
		fields["effective_deadline_reached"] = !ended.Before(deadline)
		fields["effective_deadline_overrun_ms"] = max(int64(0), ended.Sub(deadline).Milliseconds())
	}
	callbackErr := event.PublicationFailure(phase)
	fields["publication_failure_present"] = callbackErr != nil
	fields["publication_failure_deadline_exceeded"] = errors.Is(callbackErr, context.DeadlineExceeded)
	fields["publication_failure_cancelled"] = errors.Is(callbackErr, context.Canceled)
	if parent != nil {
		fields["parent_context_cancelled"] = errors.Is(parent.Err(), context.Canceled)
		fields["parent_context_deadline_exceeded"] = errors.Is(parent.Err(), context.DeadlineExceeded)
	}
}
