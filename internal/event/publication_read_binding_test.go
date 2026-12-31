package event

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/stretchr/testify/require"
)

func TestPublicationReadFactCannotMoveAcrossFrameOrCancellationStage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent := context.Background()
		start := time.Now()
		phase, window := answerwindow.New(parent, parent, start.Add(5*time.Second), start.Add(12*time.Second),
			4*time.Second, true, func(context.Context) (bool, error) { return false, nil })
		defer window.Close()
		for _, at := range []time.Duration{3 * time.Second, 6 * time.Second, 9 * time.Second} {
			time.Sleep(time.Until(start.Add(at)))
			require.NoError(t, window.AuthorizedBody(time.Now()))
		}
		frame, done := PublicationContext(phase, parent)
		defer done()
		child, cancel := context.WithCancel(frame)
		cancel()
		early := ObservePublicationRead(frame, context.DeadlineExceeded)
		time.Sleep(4 * time.Second)
		require.NotNil(t, window.OverallDeadlineCause())
		actual := ObservePublicationRead(frame, context.Canceled)
		at, ok := PublicationReadTime(actual)
		require.True(t, ok)
		require.True(t, IsOverallPublicationReadDeadline(frame,
			BindOverallPublicationReadDeadline(frame, actual, at)))
		lateChild := ObservePublicationRead(child, context.Canceled)
		require.False(t, IsOverallPublicationReadDeadline(frame,
			BindOverallPublicationReadDeadline(frame, lateChild, at)), "the child was cancelled at 9s, not by overall")
		otherFrame, otherDone := PublicationContext(phase, parent)
		defer otherDone()
		require.False(t, IsOverallPublicationReadDeadline(otherFrame,
			BindOverallPublicationReadDeadline(otherFrame, actual, at)))
		require.False(t, IsOverallPublicationReadDeadline(frame,
			BindOverallPublicationReadDeadline(frame, early, at)),
			"a supplied late timestamp cannot replace the read fact")
		require.False(t, IsOverallPublicationReadDeadline(frame,
			BindOverallPublicationReadDeadline(frame, context.Canceled, at)), "bare errors have no read fact")
		require.False(t, IsOverallPublicationReadDeadline(frame,
			BindOverallPublicationReadDeadline(frame, errors.Join(actual, context.Canceled), at)))
	})
}
