package agent

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/stretchr/testify/require"
)

func TestSynthesisEndDiagnosticsDoNotEquateElapsedDeadlineWithReturnedCause(t *testing.T) {
	for _, deadlineError := range []bool{false, true} {
		t.Run(map[bool]string{false: "seal_cancelled", true: "returned_deadline"}[deadlineError], func(t *testing.T) {
			parent, cancelParent := context.WithCancel(context.Background())
			defer cancelParent()
			phase, cancel := context.WithTimeout(parent, time.Hour)
			defer cancel()
			ctx := event.CapturePublications(phase)
			deadline, _ := phase.Deadline()
			started := deadline.Add(-53439 * time.Millisecond)
			ended := deadline.Add(32 * time.Millisecond)
			cancelParent()
			var returned error = context.Canceled
			if deadlineError {
				returned = context.DeadlineExceeded
			}
			fields := map[string]interface{}{"deadline_limit": "overall"}
			synthesisBudgetEndFields(fields, ctx, parent, returned, started, ended)
			require.EqualValues(t, 53471, fields["duration_ms"])
			require.EqualValues(t, 32, fields["effective_deadline_overrun_ms"])
			require.Equal(t, true, fields["effective_deadline_reached"])
			require.Equal(t, deadlineError, fields["deadline_exceeded"])
			require.Equal(t, !deadlineError, fields["cancelled"])
			require.Equal(t, "cancelled", fields["phase_context_error"])
			require.Equal(t, true, fields["parent_context_cancelled"])
			require.Equal(t, false, fields["publication_failure_present"])
			for key, value := range fields {
				require.NotContains(t, key, "content")
				require.NotContains(t, key, "session")
				require.NotContains(t, key, "query")
				_, absoluteTime := value.(time.Time)
				require.False(t, absoluteTime)
			}
		})
	}
}
