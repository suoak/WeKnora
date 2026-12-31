package answerwindow

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWindowTimerCannotConfirmAnotherAuthorization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		_, w := New(t.Context(), t.Context(), start.Add(180*time.Second),
			start.Add(240*time.Second), 60*time.Second, true,
			func(context.Context) (bool, error) { return false, nil })
		defer w.Close()
		time.Sleep(160 * time.Second)
		require.NoError(t, w.AuthorizedBody(time.Now()))
		time.Sleep(19 * time.Second)
		proof, err := w.BeginProof()
		require.NoError(t, err)
		time.Sleep(2 * time.Second)
		synctest.Wait() // The timer's own fresh empty snapshot has completed.
		require.True(t, w.Locked())
		require.NoError(t, w.CheckLocal(), "the window is live; this says nothing about the old proof")
		require.ErrorIs(t, proof.CheckLocal(), ErrFreshSnapshotRequired)
		fresh, err := w.BeginProof()
		require.NoError(t, err)
		require.NoError(t, fresh.CheckLocal())
		require.ErrorIs(t, proof.CheckLocal(), ErrFreshSnapshotRequired, "refresh cannot retroactively sign it")
	})
}

func TestWindowReadyUncertaintyWinsOverUnqualifiedCutoff(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(map[bool]string{false: "unknown", true: "pending"}[pending], func(t *testing.T) {
			now := time.Now()
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(context.Canceled)
			read := &snapshotRead{
				done: make(chan struct{}), started: now.Add(-time.Second), finished: now, pending: pending,
			}
			if !pending {
				read.err = errors.New("strict snapshot unavailable")
			}
			close(read.done)
			w := &Window{
				ctx: ctx, parent: t.Context(), cancel: cancel, cutoff: now,
				hard: now.Add(time.Minute), budget: time.Minute, read: read,
			}
			require.ErrorIs(t, w.Check(), ErrPendingInput)
			require.True(t, w.NoFurtherRequests(), "ready uncertain input cannot admit fallback or another model")
		})
	}
}
