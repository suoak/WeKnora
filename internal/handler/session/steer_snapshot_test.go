package session

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/stream"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

func TestSteerSnapshotDoesNotConsumeOrTrustTimestamp(t *testing.T) {
	ctx := context.Background()
	mgr := stream.NewMemoryStreamManager()
	sink := newSteerSink(ctx, "s", "r", &types.Message{ID: "m"}, nil, mgr)
	pending, err := sink.HasPendingSteer(ctx, "s", "m")
	require.NoError(t, err)
	require.False(t, pending)
	after := steerEventWithDelivery("after", "next turn", steerDeliveryAfter)
	inject := steerEventWithDelivery("inject", "additional instruction", steerDeliveryInject)
	inject.Timestamp = time.Unix(1, 0) // Old time cannot authorize an already superseded answer.
	require.NoError(t, mgr.AppendSteerEvents(ctx, "s", "m", []interfaces.StreamEvent{after, inject}))
	for range 3 {
		pending, err = sink.HasPendingSteer(ctx, "s", "m")
		require.NoError(t, err)
		require.True(t, pending)
		require.Empty(t, sink.InjectedIDs())
		require.Zero(t, sink.DrainedOffset())
	}
	rows, next, err := sink.PollSteer(ctx, "s", "m", 0)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "inject", rows[0]["id"])
	rows, _, err = sink.PollSteer(ctx, "s", "m", next)
	require.NoError(t, err)
	require.Empty(t, rows, "the original drain remains the only consumer")
	pending, err = sink.HasPendingSteer(ctx, "s", "m")
	require.NoError(t, err)
	require.False(t, pending, "after delivery and already injected records are excluded")
}

type snapshotLegacyReader struct {
	interfaces.StreamManager
	reads int
}

func (s *snapshotLegacyReader) GetSteerEvents(context.Context, string, string,
	int,
) ([]interfaces.StreamEvent, int, error) {
	s.reads++
	return nil, 0, nil // A fallback would incorrectly interpret failure as an empty queue.
}

type snapshotFailingReader struct {
	*snapshotLegacyReader
	strictReads int
}

func (s *snapshotFailingReader) ReadSteerEventsStrict(context.Context, string,
	string,
) ([]interfaces.StreamEvent, error) {
	s.strictReads++
	return nil, errors.New("fixture strict read unavailable")
}

func TestSteerSnapshotFailureNeverFallsBackToCompatibilityRead(t *testing.T) {
	ctx := context.Background()
	for _, strict := range []bool{false, true} {
		legacy := &snapshotLegacyReader{StreamManager: stream.NewMemoryStreamManager()}
		var mgr interfaces.StreamManager = legacy
		failing := &snapshotFailingReader{snapshotLegacyReader: legacy}
		if strict {
			mgr = failing
		}
		sink := newSteerSink(ctx, "s", "r", &types.Message{ID: "m"}, nil, mgr)
		pending, err := sink.HasPendingSteer(ctx, "s", "m")
		require.Error(t, err, "unavailable or failed strict reads are unknown")
		require.False(t, pending)
		require.Zero(t, legacy.reads)
		if strict {
			require.Equal(t, 1, failing.strictReads)
		}
		require.Empty(t, sink.InjectedIDs())
		require.Zero(t, sink.DrainedOffset())
	}
}
