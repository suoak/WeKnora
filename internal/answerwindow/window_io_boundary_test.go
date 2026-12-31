package answerwindow

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWindowSnapshotNeverHoldsStateMutexAcrossIO(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		entered, release := make(chan struct{}), make(chan struct{})
		_, w := New(t.Context(), t.Context(), start.Add(180*time.Second),
			start.Add(240*time.Second), 60*time.Second, true, func(context.Context) (bool, error) {
				close(entered)
				<-release
				return false, nil
			})
		defer w.Close()
		checked, rejected := make(chan error, 1), make(chan struct{})
		go func() { checked <- w.Check() }()
		<-entered
		denial := errors.New("fixture live denial")
		go func() { w.Reject(denial); close(rejected) }()
		synctest.Wait()
		returnedWithoutIO := false
		select {
		case <-rejected:
			returnedWithoutIO = true
		default:
		}
		close(release) // Always release the old implementation before asserting the regression.
		<-rejected
		<-checked
		require.True(t, returnedWithoutIO, "live rejection must not wait for a blocked queue read")
		require.ErrorIs(t, w.Check(), denial)
	})
}

func TestWindowUnpromotedSnapshotCallerReturnsAtRetrievalCutoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		_, w := New(t.Context(), t.Context(), start.Add(180*time.Second),
			start.Add(240*time.Second), 60*time.Second, true, func(ctx context.Context) (bool, error) {
				<-ctx.Done()
				return false, ctx.Err()
			})
		defer w.Close()
		time.Sleep(179 * time.Second)
		err := w.Check()
		require.Error(t, err)
		require.Equal(t, start.Add(180*time.Second), time.Now(), "the caller, not just its provider, exits at cutoff")
		require.False(t, w.Locked())
	})
}
