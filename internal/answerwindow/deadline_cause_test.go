package answerwindow

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWindowWinningDeadlineCauseCannotBeBorrowedByLaterTimer(t *testing.T) {
	for _, mode := range []string{"idle", "overall", "parent"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent, cancel := context.WithCancel(context.Background())
				defer cancel()
				start := time.Now()
				phase, window := New(parent, parent, start.Add(5*time.Second), start.Add(12*time.Second),
					4*time.Second, true, func(context.Context) (bool, error) { return false, nil })
				defer window.Close()
				for _, at := range []time.Duration{3 * time.Second, 6 * time.Second} {
					time.Sleep(time.Until(start.Add(at)))
					require.NoError(t, window.AuthorizedBody(time.Now()))
				}
				time.Sleep(3 * time.Second)
				switch mode {
				case "overall":
					require.NoError(t, window.AuthorizedBody(time.Now()))
				case "parent":
					cancel()
				}
				time.Sleep(time.Until(start.Add(13 * time.Second)))
				synctest.Wait()
				switch mode {
				case "idle":
					require.Same(t, window.idleCause, context.Cause(phase))
					require.Nil(t, window.OverallDeadlineCause())
				case "overall":
					require.Same(t, window.overallCause, context.Cause(phase))
					require.Same(t, window.overallCause, window.OverallDeadlineCause())
				case "parent":
					require.ErrorIs(t, context.Cause(phase), context.Canceled)
					require.Nil(t, window.OverallDeadlineCause())
				}
			})
		})
	}
}
