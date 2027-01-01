package session

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/stream"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

func TestOrdinaryCoalesceProductionQueueStrictSnapshot(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store := stream.NewMemoryStreamManager()
	sink := newSteerSink(ctx, "s", "request", nil, nil, store)
	require.NoError(t, store.AppendSteerEvents(ctx, "s", "m", []interfaces.StreamEvent{{
		ID: "after", Type: types.ResponseTypeSteer,
		Data: map[string]interface{}{"delivery": steerDeliveryAfter, "content": "synthetic after-turn"},
	}}))
	pending, err := sink.HasPendingSteer(ctx, "s", "m")
	require.NoError(t, err)
	require.False(t, pending)
	require.NoError(t, store.AppendSteerEvents(ctx, "s", "m", []interfaces.StreamEvent{{
		ID: "inject", Type: types.ResponseTypeSteer,
		Data: map[string]interface{}{"delivery": steerDeliveryInject, "content": "synthetic inject"},
	}}))
	for range 2 {
		pending, err = sink.HasPendingSteer(ctx, "s", "m")
		require.NoError(t, err)
		require.True(t, pending)
	}
	rows, err := store.ReadSteerEventsStrict(ctx, "s", "m")
	require.NoError(t, err)
	require.Len(t, rows, 2, "the real sink must take non-consuming snapshots from the real memory backend")
	cancel()
	_, err = sink.HasPendingSteer(ctx, "s", "m")
	require.ErrorIs(t, err, context.Canceled)
}
