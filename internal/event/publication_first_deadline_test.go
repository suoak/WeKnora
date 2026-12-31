package event

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/stretchr/testify/require"
)

func TestPublicationReadReturningAfterHardCannotBorrowEarlierIdleExpiry(t *testing.T) {
	for _, mode := range []string{"idle_first", "overall_first", "parent_first"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent, cancel := context.WithCancel(context.Background())
				defer cancel()
				start := time.Now()
				phase, window := answerwindow.New(parent, parent, start.Add(5*time.Second),
					start.Add(12*time.Second), 4*time.Second, true,
					func(context.Context) (bool, error) { return false, nil })
				defer window.Close()
				for _, at := range []time.Duration{3 * time.Second, 6 * time.Second} {
					time.Sleep(time.Until(start.Add(at)))
					require.NoError(t, window.AuthorizedBody(time.Now()))
				}
				work, done := PublicationContext(phase, parent)
				defer done()
				if mode == "overall_first" {
					time.Sleep(3 * time.Second)
					require.NoError(t, window.AuthorizedBody(time.Now()))
				} else if mode == "parent_first" {
					time.Sleep(3 * time.Second)
					cancel()
				}
				time.Sleep(time.Until(start.Add(10 * time.Second)))
				synctest.Wait()
				if mode == "overall_first" {
					require.NoError(t, phase.Err())
				} else {
					require.Error(t, phase.Err(), "the earlier interruption really happened before overall")
				}
				// A dependency that ignores cancellation returns only after hard.
				time.Sleep(time.Until(start.Add(13 * time.Second)))
				observed := ObservePublicationRead(work, context.Canceled)
				marked := BindOverallPublicationReadDeadline(work, observed, time.Now())
				require.Equal(t, mode == "overall_first", IsOverallPublicationReadDeadline(work, marked))
				if mode != "parent_first" {
					require.NoError(t, parent.Err())
				}
			})
		})
	}
}
