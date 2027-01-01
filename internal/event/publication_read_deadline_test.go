package event

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/stretchr/testify/require"
)

func TestOverallReadDeadlineRequiresSameUnwrittenFrameAndHardLimit(t *testing.T) {
	for _, mode := range []string{
		"hard", "idle", "parent_cancel", "refusal", "pending", "unknown_write",
		"mixed_cause", "read_returned_before_deadline",
	} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent, cancel := context.WithCancel(context.Background())
				defer cancel()
				start := time.Now()
				phase, window := answerwindow.New(parent, parent, start.Add(5*time.Second),
					start.Add(12*time.Second), 4*time.Second, true,
					func(context.Context) (bool, error) { return false, nil })
				defer window.Close()
				time.Sleep(3 * time.Second)
				require.NoError(t, window.AuthorizedBody(time.Now()))
				work, done := PublicationContext(phase, parent)
				defer done()
				require.False(t, IsOverallPublicationReadDeadline(work,
					BindOverallPublicationReadDeadline(work,
						ObservePublicationRead(work, context.DeadlineExceeded), time.Now())))
				if mode == "idle" {
					time.Sleep(4 * time.Second)
					synctest.Wait()
					require.Error(t, phase.Err())
					require.False(t, IsOverallPublicationReadDeadline(work,
						BindOverallPublicationReadDeadline(work,
							ObservePublicationRead(work, context.Canceled), time.Now())))
					return
				}
				for _, at := range []time.Duration{6 * time.Second, 9 * time.Second} {
					time.Sleep(time.Until(start.Add(at)))
					require.NoError(t, window.AuthorizedBody(time.Now()))
				}
				switch mode {
				case "parent_cancel":
					cancel()
				case "refusal":
					window.Reject(errors.New("actual guard refusal"))
				case "pending":
					window.Reject(answerwindow.ErrPendingInput)
				case "unknown_write":
					require.ErrorIs(t, CommitPublication(work, func() error {
						time.Sleep(time.Until(start.Add(12 * time.Second)))
						return context.DeadlineExceeded
					}), context.DeadlineExceeded)
				}
				var earlyRead error
				if mode == "read_returned_before_deadline" {
					time.Sleep(time.Until(start.Add(11 * time.Second)))
					earlyRead = ObservePublicationRead(work, context.Canceled)
				}
				time.Sleep(time.Until(start.Add(12 * time.Second)))
				// Drain the timer callback before observing the read at the exact boundary.
				synctest.Wait()
				readErr := context.Canceled
				if mode == "mixed_cause" {
					readErr = errors.Join(readErr, errors.New("unknown read cleanup"))
				}
				at := time.Now()
				if mode == "read_returned_before_deadline" {
					at = start.Add(11 * time.Second)
				}
				observedRead := ObservePublicationRead(work, readErr)
				if earlyRead != nil {
					observedRead = earlyRead
				}
				marked := BindOverallPublicationReadDeadline(work, observedRead, at)
				require.Equal(t, mode == "hard", IsOverallPublicationReadDeadline(work, marked))
				if mode != "hard" {
					return
				}
				require.ErrorIs(t, marked, context.DeadlineExceeded)
				require.ErrorIs(t, marked, context.Canceled, "retain the actual interrupted query error")
				require.False(t, IsUncommittedPhaseDeadline(marked), "this result never permits another request")
				require.True(t, IsOverallPublicationReadDeadline(work, fmt.Errorf("wrapper: %w", marked)))
				require.False(t, IsOverallPublicationReadDeadline(work, errors.Join(marked, errors.New("unknown"))))
				require.False(t, IsOverallPublicationReadDeadline(work, context.DeadlineExceeded))
				other, otherDone := PublicationContext(phase, parent)
				defer otherDone()
				require.False(t, IsOverallPublicationReadDeadline(other, marked))
			})
		})
	}
}

func TestOverallReadDeadlineRejectsContextWithoutAnswerWindow(t *testing.T) {
	phase, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	work, done := PublicationContext(phase, context.Background())
	defer done()
	require.False(t, IsOverallPublicationReadDeadline(work,
		BindOverallPublicationReadDeadline(work,
			ObservePublicationRead(work, context.DeadlineExceeded), time.Now())))
}
