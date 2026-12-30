package session

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestScopedPublicationDiagnosticLogsDropRequestLoggerFields(t *testing.T) {
	var output bytes.Buffer
	previous := logger.GetLogger(context.Background()).Logger.Out
	logger.SetOutput(&output)
	t.Cleanup(func() { logger.SetOutput(previous) })
	ctx := logger.WithRequestID(context.Background(), "external-request-marker")
	ctx = logger.WithField(ctx, "user_id", "external-identity-marker")
	ctx = logger.WithField(ctx, "content", "external-body-marker")
	logScopedPublicationFailure(ctx, "evidence_provider", time.Now(), errors.New("external-error-marker"), 0)
	logScopedProofClear(ctx, time.Now(), nil)
	text := output.String()
	require.Contains(t, text, "publication_guard_failed")
	require.Contains(t, text, "proof_clear_end")
	for _, marker := range []string{
		"external-request-marker", "external-identity-marker", "external-body-marker",
		"external-error-marker",
	} {
		require.NotContains(t, text, marker)
	}
}

func TestScopedStreamWrappedPhaseDenialSealsBeforeRecovery(t *testing.T) {
	h, parent, stream, messages, base, _, _ := scopedStreamFixture(t)
	phase, cancel := context.WithDeadline(parent, time.Now().Add(-time.Second))
	defer cancel()
	work, done := event.PublicationContext(phase, parent)
	defer done()
	marker := event.CheckPublication(work)
	require.True(t, event.IsUncommittedPhaseDeadline(marker))
	manager := &scopedProofStreamManager{StreamManager: base, handler: h, stream: stream, tenant: 1}
	err := manager.failLocked(work, "s", "m", messages, &publicationDenialWrapper{cause: marker})
	require.ErrorIs(t, err, access.ErrForbidden)
	require.True(t, stream.proofSealed)
	require.Equal(t, 1, messages.clears)
	require.Equal(t, "access_denied", stream.getFailureTerminal().Code)
	require.Equal(t, "none", stream.getFailureTerminal().DeadlineOrigin)
}

type publicationDenialWrapper struct{ cause error }

func (*publicationDenialWrapper) Error() string        { return "synthetic denied wrapper" }
func (e *publicationDenialWrapper) Unwrap() error      { return e.cause }
func (*publicationDenialWrapper) Is(target error) bool { return target == access.ErrForbidden }

func TestScopedPublicationDiagnosticsDoNotReclassifyBareQueryDeadline(t *testing.T) {
	parent := context.Background()
	phase, cancel := context.WithTimeout(parent, time.Hour)
	defer cancel()
	deadline, _ := phase.Deadline()
	work, done := event.PublicationContext(phase, parent)
	defer done()
	for _, denied := range []bool{false, true} {
		err := context.DeadlineExceeded
		if denied {
			err = access.ErrForbidden
		}
		fields := scopedPublicationFailureFields(work, err,
			deadline.Add(-time.Millisecond), deadline.Add(time.Millisecond))
		require.EqualValues(t, 2, fields["stage_ms"])
		require.Equal(t, true, fields["phase_deadline_reached"])
		require.Equal(t, denied, fields["cause_forbidden"])
		require.Equal(t, !denied, fields["cause_deadline_exceeded"])
		require.Equal(t, false, fields["uncommitted_phase_deadline"])
		require.Equal(t, false, fields["parent_checkpoint"])
		require.Equal(t, "none", fields["request_context_error"])
		require.NoError(t, parent.Err())
		require.False(t, event.IsUncommittedPhaseDeadline(err))
	}
}

func TestScopedStreamServerDeadlineCauseControls(t *testing.T) {
	for _, mode := range []string{
		"trusted", "bare_query", "mixed_denial", "wrapped_denial", "mixed_unknown", "mixed_query",
		"other_frame", "denial_and_coverage",
	} {
		t.Run(mode, func(t *testing.T) {
			h, root, stream, messages, base, _, _ := scopedStreamFixture(t)
			parent, cancel := context.WithDeadline(root, time.Now().Add(-time.Second))
			defer cancel()
			stream.cancel = cancel
			work, done := event.PublicationContext(parent, parent)
			defer done()
			cause := event.CheckPublication(work)
			require.True(t, event.IsParentPublicationDeadline(work, cause))
			switch mode {
			case "bare_query":
				cause = context.DeadlineExceeded
			case "mixed_denial":
				cause = errors.Join(cause, access.ErrForbidden)
			case "wrapped_denial":
				cause = &publicationDenialWrapper{cause: cause}
			case "mixed_unknown":
				cause = errors.Join(cause, errors.New("synthetic unknown"))
			case "mixed_query":
				cause = errors.Join(cause, context.DeadlineExceeded)
			case "other_frame":
				other, otherDone := event.PublicationContext(parent, parent)
				defer otherDone()
				cause = event.CheckPublication(other)
			case "denial_and_coverage":
				cause = errors.Join(cause, access.ErrForbidden, access.ErrWebKnowledgeCoverageTimeout)
			}
			manager := &scopedProofStreamManager{StreamManager: base, handler: h, stream: stream, tenant: 1}
			err := manager.failLocked(work, "s", "m", messages, cause)
			require.True(t, stream.proofSealed)
			require.Equal(t, 1, messages.clears)
			terminal := stream.getFailureTerminal()
			require.NotNil(t, terminal)
			if mode == "trusted" {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.NotErrorIs(t, err, access.ErrForbidden)
				require.Equal(t, "deadline_exceeded", terminal.Code)
				require.Equal(t, "parent", terminal.DeadlineOrigin)
			} else {
				require.ErrorIs(t, err, access.ErrForbidden)
				require.Equal(t, "access_denied", terminal.Code)
				require.Equal(t, "none", terminal.DeadlineOrigin)
			}
			for _, frame := range base.events {
				require.NotEqual(t, types.ResponseTypeAnswer, frame.Type)
				require.NotEqual(t, types.ResponseTypeComplete, frame.Type)
			}
		})
	}
}

func TestScopedStreamEarlierPhaseCheckpointKeepsExistingContract(t *testing.T) {
	h, parent, stream, messages, base, _, _ := scopedStreamFixture(t)
	phase, cancel := context.WithDeadline(parent, time.Now().Add(-time.Second))
	defer cancel()
	work, done := event.PublicationContext(phase, parent)
	defer done()
	cause := event.CheckPublication(work)
	require.True(t, event.IsUncommittedPhaseDeadline(cause))
	manager := &scopedProofStreamManager{StreamManager: base, handler: h, stream: stream, tenant: 1}
	err := manager.failLocked(work, "s", "m", messages, cause)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, stream.proofSealed)
	require.Zero(t, messages.clears)
	require.Empty(t, base.events)
	require.NoError(t, parent.Err())
}
