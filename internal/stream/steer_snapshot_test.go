package stream

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type strictSteerReader interface {
	ReadSteerEventsStrict(context.Context, string, string) ([]interfaces.StreamEvent, error)
}

func TestStrictSteerSnapshotReadOnlyAndUnknown(t *testing.T) {
	ctx := context.Background()
	redis, mini := newTestRedisStreamManager(t, time.Hour)
	memory := NewMemoryStreamManager()
	t.Cleanup(func() { _ = memory.Close() })
	for _, mgr := range []interfaces.StreamManager{memory, redis} {
		reader, ok := mgr.(strictSteerReader)
		require.True(t, ok)
		events, err := reader.ReadSteerEventsStrict(ctx, "s", "m")
		require.NoError(t, err)
		require.Empty(t, events)
		old := time.Unix(1, 0)
		require.NoError(t, mgr.AppendSteerEvents(ctx, "s", "m", []interfaces.StreamEvent{{
			ID: "old-time-late-arrival", Type: types.ResponseTypeSteer, Content: "queued",
			Timestamp: old, Data: map[string]interface{}{"delivery": "inject"},
		}}))
		for range 2 {
			events, err = reader.ReadSteerEventsStrict(ctx, "s", "m")
			require.NoError(t, err)
			require.Len(t, events, 1)
			require.Equal(t, old, events[0].Timestamp)
			require.NotContains(t, events[0].Data, "consumed")
		}
		original, next, err := mgr.GetSteerEvents(ctx, "s", "m", 0)
		require.NoError(t, err)
		require.Equal(t, 1, next)
		require.Len(t, original, 1)
	}
	key := redis.buildSteerKey("s", "m")
	_, err := mini.Push(key, "not-json")
	require.NoError(t, err)
	_, err = redis.ReadSteerEventsStrict(ctx, "s", "m")
	require.Error(t, err, "a corrupt record must never become an empty queue")
	// The old reader's compatibility behavior is unchanged.
	old, next, err := redis.GetSteerEvents(ctx, "s", "m", 0)
	require.NoError(t, err)
	require.Len(t, old, 1)
	require.Equal(t, 2, next)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	for _, reader := range []strictSteerReader{memory, redis} {
		_, err = reader.ReadSteerEventsStrict(canceled, "s", "m")
		require.ErrorIs(t, err, context.Canceled)
	}
}
