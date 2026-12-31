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
		entered, release, reclaimed := make(chan struct{}), make(chan struct{}), make(chan struct{})
		var calls atomic.Int64
		_, w := New(t.Context(), t.Context(), start.Add(180*time.Second),
			start.Add(240*time.Second), 60*time.Second, true, func(context.Context) (bool, error) {
				calls.Add(1)
				close(entered)
				<-release // Deliberately ignores ctx, like a contended Memory RLock.
				defer close(reclaimed)
				return false, nil
			})
		defer w.Close()
		time.Sleep(179 * time.Second)
		result := make(chan error, 1)
		go func() { result <- w.Check() }()
		<-entered
		time.Sleep(time.Second)
		synctest.Wait()
		returned := false
		var err error
		select {
		case err = <-result:
			returned = true
		default:
		}
		returnedAt := time.Now()
		close(release) // Cleanup also happens when the old synchronous implementation fails.
		<-reclaimed
		synctest.Wait() // The worker must finish merging its late result before the next check.
		if !returned {
			err = <-result
		}
		require.True(t, returned, "caller returned before the uncooperative read was released")
		require.Error(t, err)
		require.Equal(t, start.Add(180*time.Second), returnedAt)
		require.Equal(t, int64(1), calls.Load())
		require.Error(t, w.Check(), "late empty result cannot restore admission or start another read")
		require.False(t, w.Locked())
	})
}
