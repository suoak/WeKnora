package access

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNativeDriverReadObservationSurvivesFacadeDelay(t *testing.T) {
	control := nativeA0Control()
	_, pool, call, _ := k1Core(t, control)
	control.queryErr = context.DeadlineExceeded
	before := time.Now()
	_, err := pool.QueryContext(call.ReadContext(), "SELECT 1")
	returned := time.Now()
	require.EqualValues(t, 1, control.queries.Load())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	cause, at := StreamReadInterruptionCause(err)
	require.ErrorIs(t, cause, context.DeadlineExceeded)
	require.False(t, at.Before(before))
	require.False(t, at.After(returned))
	// A later facade observation must preserve the driver's original result.
	wrapped := ObserveStreamProofReadError(err)
	_, later := StreamReadInterruptionCause(wrapped)
	require.Equal(t, at, later)
}

func TestStreamReadObservationBeforeLoggingCannotBeRetimestamped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		at := time.Now()
		read := ObserveStreamProofReadError(context.DeadlineExceeded)
		time.Sleep(4 * time.Second)
		mapped := (proofDiagnostics{preserveReadCause: true}).readError(read)
		cause, actual := StreamReadInterruptionCause(mapped)
		require.ErrorIs(t, cause, context.DeadlineExceeded)
		require.Equal(t, at, actual)
		mixed := errors.Join(read, ErrNativeWikiNamespaceExpired)
		require.False(t, IsStreamReadInterruption((proofDiagnostics{preserveReadCause: true}).readError(mixed)))
		partlyObserved := errors.Join(read, context.Canceled)
		require.False(t, IsStreamReadInterruption(ObserveStreamProofReadError(partlyObserved)))
		partlyMapped := (proofDiagnostics{preserveReadCause: true}).readError(partlyObserved)
		require.False(t, IsStreamReadInterruption(partlyMapped))
	})
}

func TestUnobservedNativeReadCannotAcquireFacadeTimestamp(t *testing.T) {
	unknown := RequireStreamProofReadObservation(context.DeadlineExceeded)
	require.ErrorIs(t, unknown, context.DeadlineExceeded)
	require.False(t, pureReadInterruption(unknown))
	cause, at := StreamReadInterruptionCause(ObserveStreamProofReadError(unknown))
	require.Nil(t, cause)
	require.True(t, at.IsZero())
	mapped := (proofDiagnostics{preserveReadCause: true}).readError(unknown)
	require.ErrorIs(t, mapped, ErrForbidden)
	require.False(t, IsStreamReadInterruption(mapped))
}

func TestNativeFinishUnobservedRowErrorCannotAcquireFacadeTimestamp(t *testing.T) {
	control := nativeA0Control()
	_, pool, call, _ := k1Core(t, control)
	control.closeErr = context.DeadlineExceeded
	rows, err := pool.QueryContext(call.ReadContext(), "SELECT 1")
	require.NoError(t, err)
	require.ErrorIs(t, rows.Close(), context.DeadlineExceeded)
	require.EqualValues(t, 1, control.queries.Load())
	finished := call.Finish(nil)
	require.ErrorIs(t, finished, context.DeadlineExceeded)
	mapped := (proofDiagnostics{preserveReadCause: true}).readError(finished)
	require.ErrorIs(t, mapped, ErrForbidden)
	require.False(t, IsStreamReadInterruption(mapped), "Finish must retain the unobserved Rows.Err boundary")
}
