package router

import (
	"context"
	"errors"
	"testing"

	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
)

func TestAssetCancellationProbeDoesNotHideBackendFailure(t *testing.T) {
	backend := errors.New("synthetic unavailable queue")
	for _, test := range []struct {
		name string
		err  error
		want error
	}{
		{"backend unavailable", backend, backend},
		{"public missing queue", asynq.ErrQueueNotFound, nil},
		{"internal missing queue", errors.New(`NOT_FOUND: queue "default" does not exist`), nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			found, err := (*asynqTaskInspector)(nil).queueStateHasMatch(context.Background(), "default", "pending",
				func(string, ...asynq.ListOption) ([]*asynq.TaskInfo, error) { return nil, test.err },
				func(string, []byte) bool { return false })
			require.False(t, found)
			require.ErrorIs(t, err, test.want)
		})
	}
}

func TestAssetCancellationProbeFailsClosedOnLaterPage(t *testing.T) {
	calls := 0
	backend := errors.New("synthetic later-page failure")
	found, err := (*asynqTaskInspector)(nil).queueStateHasMatch(context.Background(), "default", "pending",
		func(string, ...asynq.ListOption) ([]*asynq.TaskInfo, error) {
			calls++
			if calls > 1 {
				return nil, backend
			}
			rows := make([]*asynq.TaskInfo, listPageSize)
			for i := range rows {
				rows[i] = &asynq.TaskInfo{Type: "unrelated"}
			}
			return rows, nil
		}, func(string, []byte) bool { return false })
	require.False(t, found)
	require.ErrorIs(t, err, backend)
	require.Equal(t, 2, calls)
}

func TestAssetCancellationProbeHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	found, err := (*asynqTaskInspector)(nil).queueStateHasMatch(ctx, "default", "pending",
		func(string, ...asynq.ListOption) ([]*asynq.TaskInfo, error) {
			t.Fatal("cancelled probe must not inspect the queue")
			return nil, nil
		}, func(string, []byte) bool { return false })
	require.False(t, found)
	require.ErrorIs(t, err, context.Canceled)
}

func TestAssetCancellationProbeCancelledDuringBackendCallDoesNotConfirmAbsence(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	found, err := (*asynqTaskInspector)(nil).queueStateHasMatch(ctx, "default", "pending",
		func(string, ...asynq.ListOption) ([]*asynq.TaskInfo, error) {
			cancel()
			return nil, nil
		}, func(string, []byte) bool { return false })
	require.False(t, found)
	require.ErrorIs(t, err, context.Canceled)
}
