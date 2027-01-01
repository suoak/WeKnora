package access

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

type claimedReadDeadline struct{}

func (claimedReadDeadline) Error() string        { return "PRIVATE opaque timeout" }
func (claimedReadDeadline) Is(target error) bool { return target == context.DeadlineExceeded }

type declaredReadDenial struct{ error }

func (declaredReadDenial) Is(target error) bool { return target == ErrForbidden }
func (e declaredReadDenial) Unwrap() error      { return e.error }

func TestStreamProofReadInterruptionRequiresPureReadLeaves(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		pure  bool
	}{
		{"deadline", context.DeadlineExceeded, true},
		{"canceled", context.Canceled, true},
		{"wrapped", fmt.Errorf("PRIVATE query: %w", context.DeadlineExceeded), true},
		{"both_context_leaves", errors.Join(context.Canceled, context.DeadlineExceeded), true},
		{"forbidden", ErrForbidden, false},
		{"mixed_forbidden", errors.Join(context.DeadlineExceeded, ErrForbidden), false},
		{"mixed_unauthorized", errors.Join(context.DeadlineExceeded, ErrUnauthorized), false},
		{"mixed_not_found", errors.Join(context.DeadlineExceeded, ErrNotFound), false},
		{"mixed_unknown", errors.Join(context.DeadlineExceeded, errors.New("PRIVATE cleanup")), false},
		{"native_expired", errors.Join(context.DeadlineExceeded, ErrNativeWikiNamespaceExpired), false},
		{"opaque_is_timeout", claimedReadDeadline{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			legacy := proofDiagnostics{}.readError(tc.cause)
			require.False(t, IsStreamReadInterruption(legacy), "non-stream errors keep their opaque contract")
			stream := (proofDiagnostics{preserveReadCause: true}).readError(ObserveStreamProofReadError(tc.cause))
			require.Equal(t, tc.pure, IsStreamReadInterruption(stream))
			require.NotContains(t, stream.Error(), "PRIVATE")
			if tc.pure {
				require.ErrorIs(t, stream, tc.cause)
				require.ErrorIs(t, stream, ErrForbidden, "ordinary access callers retain the opaque refusal")
				require.False(t, IsStreamReadInterruption(tc.cause), "bare query error is not a server read result")
				require.True(t, IsStreamReadInterruption(fmt.Errorf("wrapper: %w", stream)))
				require.False(t, IsStreamReadInterruption(errors.Join(stream, ErrForbidden)))
				require.False(t, IsStreamReadInterruption(errors.Join(stream, errors.New("unknown"))))
				require.False(t, IsStreamReadInterruption(declaredReadDenial{stream}))
			}
		})
	}
}

func TestStreamProofReadReturnTimePrecedesDelayedDiagnostics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		returned := time.Now()
		read := ObserveStreamProofReadError(context.DeadlineExceeded)
		marked := (proofDiagnostics{preserveReadCause: true}).readError(read)
		time.Sleep(time.Second) // A synchronous diagnostic/consumer may return later.
		at, cause := StreamReadInterruptionCause(marked)
		require.ErrorIs(t, cause, context.DeadlineExceeded)
		require.Equal(t, returned, at)
		require.True(t, at.Before(time.Now()))
	})
}

func TestStreamProofReadInterruptionRetainsRepositoryNotFoundClassification(t *testing.T) {
	diag := proofDiagnostics{preserveReadCause: true, notFound: func(error) bool { return true }}
	require.ErrorIs(t, diag.readError(context.DeadlineExceeded), ErrForbidden)
}

func TestStreamProofNativeFinishDoesNotEraseMixedLifecycleFailure(t *testing.T) {
	control := nativeA0Control()
	owner, pool, call, _ := k1Core(t, control)
	control.queryErr = context.DeadlineExceeded
	require.NoError(t, call.ReadContext().Err())
	_, queryErr := pool.QueryContext(call.ReadContext(), "SELECT 1")
	require.ErrorIs(t, queryErr, context.DeadlineExceeded)
	require.EqualValues(t, 1, control.queries.Load(), "the instrumented SQL driver actually returned the read error")
	// Finish is real production lifecycle code. Expiry is not interchangeable
	// with a pure query timeout, even if the query itself returned a deadline.
	owner.state.cancel()
	require.ErrorIs(t, call.ReadContext().Err(), context.Canceled)
	finished := call.Finish(queryErr)
	require.ErrorIs(t, finished, context.DeadlineExceeded)
	require.ErrorIs(t, finished, ErrNativeWikiNamespaceExpired)
	mapped := (proofDiagnostics{preserveReadCause: true}).readError(finished)
	require.ErrorIs(t, mapped, ErrForbidden)
	require.False(t, IsStreamReadInterruption(mapped))
	at, cause := StreamReadInterruptionCause(mapped)
	require.Nil(t, cause)
	require.True(t, at.IsZero())
}
