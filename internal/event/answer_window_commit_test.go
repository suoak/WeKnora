package event

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/stretchr/testify/require"
)

func TestAnswerWindowSourceCommitDoesNotReadQueueAfterProof(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var reads atomic.Int64
		phase, window := answerwindow.New(t.Context(), t.Context(), start.Add(180*time.Second),
			start.Add(240*time.Second), 60*time.Second, true, func(context.Context) (bool, error) {
				reads.Add(1)
				return false, nil
			})
		defer window.Close()
		time.Sleep(160 * time.Second)
		require.NoError(t, window.AuthorizedBody(time.Now()))
		time.Sleep(30 * time.Second)
		require.NoError(t, window.Check()) // Strict control-input read precedes the final live proof.
		before := reads.Load()
		ctx, stop := PublicationContext(phase, t.Context())
		defer stop()
		appends := 0
		require.NoError(t, CommitPublication(ctx, func() error { appends++; return nil }))
		require.Equal(t, before, reads.Load())
		require.Equal(t, 1, appends)
	})
}
