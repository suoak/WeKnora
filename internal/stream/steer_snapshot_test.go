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
	redis, _ := newTestRedisStreamManager(t, time.Hour)
	memory := NewMemoryStreamManager()
	for _, mgr := range []interfaces.StreamManager{memory, redis} {
		reader, ok := mgr.(strictSteerReader)
		require.True(t, ok)
		events, err := reader.ReadSteerEventsStrict(ctx, "s", "m")
		require.NoError(t, err)
		require.Empty(t, events)
		require.NoError(t, mgr.SetLiveRun(ctx, "s", "m", "r"))
		old := time.Unix(1, 0)
		require.NoError(t, mgr.AppendSteerEvents(ctx, "s", "m", []interfaces.StreamEvent{{
			ID: "old-time-late-arrival", Type: types.ResponseTypeSteer, Content: "queued",
			Timestamp: old, Data: map[string]interface{}{"delivery": "inject"},
		}}))
		for range 2 {
			events, err = reader.ReadSteerEventsStrict(ctx, "s", "m")
			require.NoError(t, err)
			require.Len(t, events, 1)
			require.True(t, old.Equal(events[0].Timestamp))
			require.NotContains(t, events[0].Data, "consumed")
		}
		live, request, err := mgr.GetLiveRun(ctx, "s")
		require.NoError(t, err)
		require.Equal(t, "m", live)
		require.Equal(t, "r", request)
		original, next, err := mgr.GetSteerEvents(ctx, "s", "m", 0)
		require.NoError(t, err)
		require.Equal(t, 1, next)
		require.Len(t, original, 1)
	}
	key := redis.buildSteerKey("s", "m")
	err := redis.client.RPush(ctx, key, "not-json").Err()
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

func TestStrictSteerSnapshotPreservesRedisLiveMarkerAndTTL(t *testing.T) {
	mgr, mini := newTestRedisStreamManager(t, time.Hour)
	ctx := context.Background()
	require.NoError(t, mgr.SetLiveRun(ctx, "s", "m", "r"))
	require.NoError(t, mgr.AppendSteerEvents(ctx, "s", "m", []interfaces.StreamEvent{{
		ID: "queued", Type: types.ResponseTypeSteer, Content: "instruction",
		Data: map[string]interface{}{"delivery": "inject"},
	}}))
	mini.FastForward(17 * time.Minute)
	markerKey, queueKey := mgr.buildLiveRunKey("s"), mgr.buildSteerKey("s", "m")
	marker, err := mini.Get(markerKey)
	require.NoError(t, err)
	markerTTL, queueTTL := mini.TTL(markerKey), mini.TTL(queueKey)
	require.Positive(t, markerTTL)
	require.Positive(t, queueTTL)
	for range 3 {
		rows, err := mgr.ReadSteerEventsStrict(ctx, "s", "m")
		require.NoError(t, err)
		require.Len(t, rows, 1)
	}
	require.Equal(t, markerTTL, mini.TTL(markerKey))
	require.Equal(t, queueTTL, mini.TTL(queueKey))
	after, err := mini.Get(markerKey)
	require.NoError(t, err)
	require.Equal(t, marker, after)
}
