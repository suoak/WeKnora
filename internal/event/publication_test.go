package event

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPublicationPhaseSourceAndCommitArePrivate(t *testing.T) {
	parent := context.Background()
	phase, cancel := context.WithDeadline(parent, time.Now().Add(-time.Second))
	defer cancel()
	work, done := PublicationContext(phase, parent)
	defer done()
	err := CheckPublication(work)
	require.True(t, IsUncommittedPhaseDeadline(err))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	called := false
	require.ErrorIs(t, CommitPublication(work, func() error { called = true; return nil }), context.DeadlineExceeded)
	require.False(t, called)
	// Merely observing a query timeout, even while the phase is expired, is
	// not a server checkpoint result and must not acquire recovery authority.
	require.False(t, IsUncommittedPhaseDeadline(context.DeadlineExceeded))
	denial := errors.New("synthetic authority denial")
	require.False(t, IsUncommittedPhaseDeadline(errors.Join(err, denial)))

	committed, committedDone := PublicationContext(AnswerCommitted(phase), parent)
	defer committedDone()
	require.NoError(t, CommitPublication(committed, func() error { called = true; return nil }))
	require.True(t, called, "only a server commit capability can preserve the authorized completion")
	require.NoError(t, context.Cause(committed))
}

func TestPublicationOriginalEngineParentCannotBeRelaxedByHandler(t *testing.T) {
	handlerRoot := context.Background()
	request, cancel := context.WithDeadline(handlerRoot, time.Now().Add(-time.Second))
	defer cancel()
	phase := PublicationParent(request, request)
	work, done := PublicationContext(phase, handlerRoot)
	defer done()
	err := CheckPublication(work)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, IsUncommittedPhaseDeadline(err))
}

func TestPublicationParentCancellationNeverRecovers(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	phase, cancelPhase := context.WithTimeout(parent, time.Second)
	defer cancelPhase()
	work, done := PublicationContext(phase, parent)
	defer done()
	cancelParent()
	err := CheckPublication(work)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, IsUncommittedPhaseDeadline(err))
}

func TestPublicationUncertainAppendCannotBecomePhaseTimeout(t *testing.T) {
	parent := context.Background()
	phase, cancel := context.WithTimeout(parent, 30*time.Millisecond)
	defer cancel()
	work, done := PublicationContext(phase, parent)
	defer done()
	err := CommitPublication(work, func() error {
		<-phase.Done()
		return context.DeadlineExceeded
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, IsUncommittedPhaseDeadline(err), "an in-flight write has an uncertain commit result")
}

func TestSynchronousPublicationFailureFeedbackPreservesDenial(t *testing.T) {
	ctx := CapturePublications(context.Background())
	phase, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	work, done := PublicationContext(phase, ctx)
	defer done()
	bus := NewEventBus()
	bus.On(EventAgentFinalAnswer, func(context.Context, Event) error { return CheckPublication(work) })
	require.Error(t, bus.Emit(ctx, Event{Type: EventAgentFinalAnswer}))
	require.True(t, IsUncommittedPhaseDeadline(PublicationFailure(ctx)))
	denial := errors.New("synthetic authority denial")
	bus.On(EventError, func(context.Context, Event) error { return denial })
	require.Error(t, bus.Emit(ctx, Event{Type: EventError}))
	require.ErrorIs(t, PublicationFailure(ctx), denial)
	require.False(t, IsUncommittedPhaseDeadline(PublicationFailure(ctx)))
}
