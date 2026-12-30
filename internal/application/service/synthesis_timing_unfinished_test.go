package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/synthesistiming"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestSynthesisTimingCanceledSnapshotDoesNotWaitForGuard(t *testing.T) {
	ctx, _, reads := synthesisGuardScope(t)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ctx, timing := synthesistiming.Begin(ctx)
	entered, release := make(chan struct{}), make(chan struct{})
	provider := &synthesisGuardProvider{frames: synthesisSixFrames(), open: func() {
		reads.mu.Lock()
		reads.docHook = func() { close(entered); <-release }
		reads.mu.Unlock()
	}}
	out, err := (&webKnowledgeGuardedChat{inner: provider}).ChatStream(ctx, nil, nil)
	require.NoError(t, err)
	<-entered
	cancel()
	// Closing the observation must return before an uncooperative dependency.
	// It is not permission to let that dependency publish after cancellation.
	fields := timing.Close(true, false)
	require.Equal(t, false, fields["timing_complete"])
	require.Equal(t, int64(1), fields["guard_validate_frame_unfinished"])
	require.Equal(t, int64(1), fields["guard_stream_unfinished"])
	close(release)
	for frame := range out {
		require.Equal(t, types.ResponseTypeError, frame.ResponseType)
	}
	require.Equal(t, int64(0), fields["guard_validate_frame_finished"])
}
