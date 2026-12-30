package event

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPublicationDiagnosticsSeparateObservedDeadlineAndContextError(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	defer cancelParent()
	phase, cancel := context.WithTimeout(parent, time.Hour)
	defer cancel()
	deadline, _ := phase.Deadline()
	work, done := PublicationContext(phase, parent)
	defer done()
	// The diagnostic clock is controlled independently of context timers. A
	// crossed observation alone must not manufacture deadline/cause authority.
	fields := PublicationContextDiagnostics(work, deadline.Add(7*time.Millisecond))
	require.Equal(t, true, fields["phase_deadline_reached"])
	require.EqualValues(t, -7, fields["phase_deadline_remaining_ms"])
	require.Equal(t, "none", fields["phase_context_error"])
	require.Equal(t, "pending", fields["publication_state"])
	require.NoError(t, phase.Err())
	require.NoError(t, CommitPublication(work, func() error { return nil }))
	fields = PublicationContextDiagnostics(work, deadline.Add(7*time.Millisecond))
	require.Equal(t, "published", fields["publication_state"])
	cancelParent()
	fields = PublicationContextDiagnostics(work, deadline.Add(7*time.Millisecond))
	require.Equal(t, "cancelled", fields["request_context_error"])
	require.Equal(t, "cancelled", fields["phase_context_error"])
	for key, value := range fields {
		require.NotContains(t, key, "content")
		require.NotContains(t, key, "session")
		require.NotContains(t, key, "identity")
		_, absoluteTime := value.(time.Time)
		require.False(t, absoluteTime, "only relative time belongs in diagnostics")
	}
}

func TestParentPublicationDeadlineRequiresPendingSameFrameAndPureCause(t *testing.T) {
	parent, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	work, done := PublicationContext(parent, parent)
	defer done()
	err := CheckPublication(work)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.True(t, IsParentPublicationDeadline(work, err))
	require.True(t, IsParentPublicationDeadline(work, fmt.Errorf("synthetic wrapper: %w", err)))
	require.False(t, IsUncommittedPhaseDeadline(err), "a parent deadline never admits recovery")
	require.False(t, IsParentPublicationDeadline(context.Background(), err),
		"a context without a frame has no capability")
	require.False(t, IsParentPublicationDeadline(work, context.DeadlineExceeded))
	require.False(t, IsParentPublicationDeadline(work, errors.Join(err, context.DeadlineExceeded)))
	require.False(t, IsParentPublicationDeadline(work, errors.Join(err, errors.New("synthetic denial"))))
	other, otherDone := PublicationContext(parent, parent)
	defer otherDone()
	require.False(t, IsParentPublicationDeadline(other, err), "one frame cannot lend its provenance")
	f := work.Value(publicationKey{}).(*publicationFrame)
	f.mu.Lock()
	f.writing = true
	f.mu.Unlock()
	require.False(t, IsParentPublicationDeadline(work, err), "an uncertain write is never a pending checkpoint")
	require.False(t, IsParentPublicationDeadline(work, CheckPublication(work)))
}

func TestParentPublicationDeadlineDoesNotConvertParentCancellation(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	phase, phaseCancel := context.WithTimeout(parent, time.Hour)
	defer phaseCancel()
	work, done := PublicationContext(phase, parent)
	defer done()
	cancel()
	err := CheckPublication(work)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, IsParentPublicationDeadline(work, err))
	require.False(t, IsUncommittedPhaseDeadline(err))
}
