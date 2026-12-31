package answerwindow

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWindowAbsoluteCutoffAndStrictSnapshot(t *testing.T) {
	for _, mode := range []string{
		"continue", "equal", "early_tool", "late_tool", "early_pending", "late_pending",
		"unknown", "crossing_snapshot", "parent_cancel", "mixed_denial",
	} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				parent, cancel := context.WithCancel(context.Background())
				defer cancel()
				var pending, unknown, crossing atomic.Bool
				var crossed, crossingStart, crossingEnd atomic.Int64
				peek := func(context.Context) (bool, error) {
					if crossing.Load() {
						crossed.Add(1)
						crossingStart.Store(time.Now().UnixNano())
						time.Sleep(2 * time.Second)
						crossingEnd.Store(time.Now().UnixNano())
					}
					if unknown.Load() {
						return false, errors.New("unavailable")
					}
					return pending.Load(), nil
				}
				ctx, w := New(parent, parent, start.Add(180*time.Second),
					start.Add(240*time.Second), 60*time.Second, true, peek)
				defer w.Close()
				deadline, ok := ctx.Deadline()
				require.True(t, ok)
				require.Equal(t, start.Add(240*time.Second), deadline, "fixed honest hard deadline")
				if mode == "equal" {
					time.Sleep(180 * time.Second)
					require.ErrorIs(t, w.AuthorizedBody(time.Now()), context.DeadlineExceeded)
					require.False(t, w.Locked(), "equality never creates a first-body candidate")
					return
				}
				time.Sleep(160 * time.Second)
				require.NoError(t, w.AuthorizedBody(time.Now()))
				require.False(t, w.Locked(), "first body reserves but does not lock")
				if mode == "early_tool" {
					time.Sleep(10 * time.Second)
					require.NoError(t, w.Tools())
				}
				if mode == "early_pending" || mode == "unknown" {
					pending.Store(mode == "early_pending")
					unknown.Store(mode == "unknown")
					require.NoError(t, w.Check(), "normal pre-cutoff semantics remain available")
				}
				if mode == "crossing_snapshot" {
					time.Sleep(19 * time.Second)
					crossing.Store(true)
					require.ErrorIs(t, w.Check(), ErrPendingInput)
					time.Sleep(time.Until(start.Add(181 * time.Second)))
					synctest.Wait() // Reclaim the deliberately uncooperative read before checking its actual end.
					require.Equal(t, int64(1), crossed.Load())
					require.Equal(t, start.Add(179*time.Second).UnixNano(), crossingStart.Load())
					require.Equal(t, start.Add(181*time.Second).UnixNano(), crossingEnd.Load())
					require.False(t, w.Locked())
					return
				}
				if mode == "parent_cancel" {
					cancel()
					require.ErrorIs(t, w.Check(), context.Canceled)
					return
				}
				if mode == "mixed_denial" {
					require.Equal(t, start.Add(160*time.Second), time.Now())
					denied := errors.New("synthetic real denial")
					w.Reject(errors.Join(denied, context.DeadlineExceeded))
					require.ErrorIs(t, w.Check(), denied)
					require.ErrorIs(t, w.Check(), context.DeadlineExceeded)
					require.False(t, w.Locked(), "mixed reasons alone do not prove a cutoff race")
					return
				}
				time.Sleep(time.Until(start.Add(180 * time.Second)))
				if mode == "early_pending" || mode == "unknown" {
					require.ErrorIs(t, w.Check(), ErrPendingInput)
					return
				}
				if mode == "early_tool" {
					require.ErrorIs(t, w.Check(), context.DeadlineExceeded)
					return
				}
				require.NoError(t, w.Check())
				require.True(t, w.Locked())
				if mode == "late_tool" {
					require.ErrorIs(t, w.Tools(), ErrLateTool)
					return
				}
				if mode == "late_pending" {
					pending.Store(true)
					require.ErrorIs(t, w.Check(), ErrPendingInput)
					return
				}
				time.Sleep(40 * time.Second)
				require.ErrorIs(t, w.Check(), context.DeadlineExceeded, "first body plus budget, without resetting")
			})
		})
	}
}

func TestWindowSlowSnapshotCannotExtendUnqualifiedProvider(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		entered, release := make(chan struct{}), make(chan struct{})
		ctx, w := New(t.Context(), t.Context(), start.Add(180*time.Second),
			start.Add(240*time.Second), 60*time.Second, true, func(context.Context) (bool, error) {
				close(entered)
				<-release
				return false, nil
			})
		defer w.Close()
		time.Sleep(179 * time.Second)
		result := make(chan error, 1)
		go func() { result <- w.Check() }()
		<-entered
		time.Sleep(time.Second)
		synctest.Wait()
		require.Error(t, ctx.Err(), "a slow control read must not keep an unqualified provider alive past 180s")
		time.Sleep(5 * time.Second)
		close(release)
		require.ErrorIs(t, <-result, ErrPendingInput, "a straddling snapshot is unknown, not an empty queue")
		require.False(t, w.Locked())
	})
}

func TestWindowPublicationDelayDoesNotResetFirstBodyBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		_, w := New(t.Context(), t.Context(), start.Add(180*time.Second),
			start.Add(240*time.Second), 60*time.Second, true, func(context.Context) (bool, error) {
				return false, nil
			})
		defer w.Close()
		time.Sleep(160 * time.Second)
		first := time.Now()
		time.Sleep(5 * time.Second) // Synchronous publication/check acknowledgement.
		require.NoError(t, w.AuthorizedBody(first))
		time.Sleep(55 * time.Second)
		require.ErrorIs(t, w.Check(), context.DeadlineExceeded)
		require.Equal(t, start.Add(220*time.Second), time.Now())
	})
}
