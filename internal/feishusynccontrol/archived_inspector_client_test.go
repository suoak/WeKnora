package feishusynccontrol

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestArchivedInspectorAcceptsProductionControlClientAndPreservesEndpoint(t *testing.T) {
	srv := miniredis.RunT(t)
	srv.RequireAuth("synthetic-only")
	base := redis.NewClient(&redis.Options{
		Addr: srv.Addr(), Password: "synthetic-only", DB: 2,
		PoolSize: 7, MaxActiveConns: 9, ReadTimeout: 17 * time.Second,
	})
	t.Cleanup(func() { _ = base.Close() })
	control, _ := NewControlClient(base)
	t.Cleanup(func() { _ = control.Close() })
	for _, parent := range []redis.UniversalClient{base, control} {
		client, err := newArchivedHeldInspectorClient(parent)
		require.NoError(t, err)
		opts := client.Options()
		require.Equal(t, base.Options().Addr, opts.Addr)
		require.Equal(t, base.Options().DB, opts.DB)
		require.Equal(t, 1, opts.MaxActiveConns)
		require.Equal(t, 1, opts.PoolSize)
		require.Equal(t, 0, opts.MaxRetries) // go-redis normalizes -1 to zero retries.
		require.Equal(t, 3*time.Second, opts.DialTimeout)
		require.Equal(t, 3*time.Second, opts.ReadTimeout)
		require.True(t, opts.ContextTimeoutEnabled)
		require.NoError(t, client.Ping(context.Background()).Err())
		require.NoError(t, client.Close())
		require.NoError(t, parent.Ping(context.Background()).Err(), "private Close must not close the parent")
	}
	require.Equal(t, 7, base.Options().PoolSize)
	require.Equal(t, 9, base.Options().MaxActiveConns)
	require.Equal(t, 17*time.Second, base.Options().ReadTimeout)
	for _, invalid := range []redis.UniversalClient{
		nil, (*redis.Client)(nil), (*ControlClient)(nil), &ControlClient{},
	} {
		client, err := newArchivedHeldInspectorClient(invalid)
		require.Nil(t, client)
		require.ErrorIs(t, err, ErrRecoveryRejected)
	}
}

func TestSyncQueueProbeMissingInspectorReturnsError(t *testing.T) {
	for _, probe := range []*SyncQueueProbe{nil, {}, {Client: redis.NewClient(&redis.Options{Addr: "127.0.0.1:0"})}} {
		if probe != nil && probe.Client != nil {
			defer func() { _ = probe.Client.Close() }()
		}
		live, err := probe.LiveSyncTasks(context.Background())
		require.Error(t, err)
		require.Nil(t, live)
	}
}
