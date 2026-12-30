package agent

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/stretchr/testify/require"
)

func TestSynthesisBudgetLogsDropExternalRequestFields(t *testing.T) {
	var output bytes.Buffer
	previous := logger.GetLogger(context.Background()).Logger.Out
	logger.SetOutput(&output)
	t.Cleanup(func() { logger.SetOutput(previous) })
	ctx := logger.WithRequestID(context.Background(), "external-synthesis-request")
	ctx = logger.WithField(ctx, "identity", "external-synthesis-identity")
	ctx = logger.WithField(ctx, "content", "external-synthesis-body")
	fields := map[string]interface{}{"deadline_limit": "overall"}
	synthesisBudgetEndFields(ctx, ctx, fields, context.Canceled, time.Now(), time.Now())
	logSynthesisBudget("synthesis_budget_end", fields)
	text := output.String()
	require.Contains(t, text, "synthesis_budget_end")
	for _, marker := range []string{
		"external-synthesis-request", "external-synthesis-identity", "external-synthesis-body",
	} {
		require.NotContains(t, text, marker)
	}
}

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
			returned := context.Canceled
			if deadlineError {
				returned = context.DeadlineExceeded
			}
			fields := map[string]interface{}{"deadline_limit": "overall"}
			synthesisBudgetEndFields(ctx, parent, fields, returned, started, ended)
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
