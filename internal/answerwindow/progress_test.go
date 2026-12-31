package answerwindow

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWindowOnlyNewAuthorizedBodyAdvancesIdleBound(t *testing.T) {
	for _, mode := range []string{
		"new_body", "same_candidate", "publication_delay", "expired", "parent_cancel", "old_callback", "parent_limit",
	} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				parent, cancel := context.WithCancel(t.Context())
				defer cancel()
				if mode == "parent_limit" {
					var stop context.CancelFunc
					parent, stop = context.WithDeadline(parent, start.Add(235*time.Second))
					defer stop()
				}
				ctx, w := New(parent, parent, start.Add(180*time.Second), start.Add(300*time.Second),
					60*time.Second, true, func(context.Context) (bool, error) { return false, nil })
				defer w.Close()
				time.Sleep(160 * time.Second)
				first := time.Now()
				require.NoError(t, w.AuthorizedBody(first))
				time.Sleep(30 * time.Second)
				candidate := time.Now()
				if mode == "same_candidate" {
					candidate = first
				}
				if mode == "publication_delay" {
					time.Sleep(5 * time.Second)
				}
				if mode == "expired" {
					time.Sleep(30 * time.Second)
					require.ErrorIs(t, w.AuthorizedBody(time.Now()), context.DeadlineExceeded)
					require.Error(t, ctx.Err(), "an already expired stream cannot revive")
					return
				}
				require.NoError(t, w.AuthorizedBody(candidate))
				if mode == "parent_cancel" {
					cancel()
					require.ErrorIs(t, w.Check(), context.Canceled)
					return
				}
				time.Sleep(time.Until(start.Add(220 * time.Second)))
				if mode == "same_candidate" {
					require.ErrorIs(t, w.Check(), context.DeadlineExceeded)
					return
				}
				require.NoError(t, ctx.Err())
				if mode == "old_callback" {
					// Emulate a callback already dequeued by the runtime before
					// Stop returned. A stale callback must arbitrate the new bound.
					w.expireAnswer()
					require.NoError(t, ctx.Err())
				}
				require.NoError(t, w.Check())
				deadline, ok := ctx.Deadline()
				require.True(t, ok)
				limit := 250 * time.Second
				if mode == "parent_limit" {
					limit = 235 * time.Second
					require.Equal(t, start.Add(limit), deadline)
				} else {
					require.Equal(t, start.Add(300*time.Second), deadline, "the hard deadline never changes")
				}
				<-ctx.Done() // Observe actual cancellation, rather than causing it by calling Check.
				require.ErrorIs(t, context.Cause(ctx), context.DeadlineExceeded)
				require.ErrorIs(t, w.Check(), context.DeadlineExceeded)
				require.Equal(t, start.Add(limit), time.Now(),
					"candidate time, not the delayed acknowledgement")
			})
		})
	}
}
