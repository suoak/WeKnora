package feishusynccontrol

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestRestrictedHoldClassificationUsesNativeDeliveryIdentity(t *testing.T) {
	serverRedis := miniredis.RunT(t)
	opt := asynq.RedisClientOpt{Addr: serverRedis.Addr()}
	client := asynq.NewClient(opt)
	t.Cleanup(func() { _ = client.Close() })
	source, run, epoch := uuid.NewString(), uuid.NewString(), uuid.NewString()
	valid := &AutomaticSourceWait{Cause: &restrictedSourceHold{source: source, run: run, epoch: epoch}}
	for _, test := range []struct {
		name, queue, taskType, source string
		tenant                        uint64
		cause                         error
		want                          bool
	}{
		{"sync", types.QueueSync, types.TypeDataSourceSync, source, 1, valid, true},
		{"approved", types.QueueApprovedSync, types.TypeDataSourceSync, source, 1, valid, true},
		{"queue_mismatch", "general", types.TypeDataSourceSync, source, 1, valid, false},
		{"payload_mismatch", types.QueueSync, types.TypeDataSourceSync, uuid.NewString(), 1, valid, false},
		{"tenant_missing", types.QueueSync, types.TypeDataSourceSync, source, 0, valid, false},
		{"task_type", types.QueueSync, "unrelated", source, 1, valid, false},
		{"wrapped", types.QueueSync, types.TypeDataSourceSync, source, 1, errors.Join(valid), false},
		{
			"ordinary_wait", types.QueueSync, types.TypeDataSourceSync, source, 1,
			&AutomaticSourceWait{Cause: errors.New("ordinary wait")}, false,
		},
		{
			"bad_epoch", types.QueueSync, types.TypeDataSourceSync, source, 1,
			&AutomaticSourceWait{Cause: &restrictedSourceHold{source: source, run: run, epoch: "bad"}}, false,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := make(chan bool, 1)
			server := asynq.NewServer(opt, asynq.Config{
				Concurrency: 1,
				Queues:      map[string]int{test.queue: 1}, TaskCheckInterval: 10 * time.Millisecond,
				ShutdownTimeout: time.Second,
			})
			require.NoError(t, server.Start(asynq.HandlerFunc(func(ctx context.Context, task *asynq.Task) error {
				result <- IsVerifiedRestrictedPolicyHoldTask(ctx, task, test.cause)
				return nil
			})))
			defer server.Shutdown()
			payload, err := json.Marshal(types.DataSourceSyncPayload{
				TenantID: test.tenant, DataSourceID: test.source, SyncLogID: run,
			})
			require.NoError(t, err)
			task := asynq.NewTask(test.taskType, payload)
			require.False(t, IsVerifiedRestrictedPolicyHoldTask(context.Background(), task, test.cause))
			_, err = client.Enqueue(task, asynq.Queue(test.queue))
			require.NoError(t, err)
			select {
			case got := <-result:
				require.Equal(t, test.want, got)
			case <-time.After(5 * time.Second):
				t.Fatal("native delivery did not reach classification")
			}
		})
	}
}

func TestRestrictedReconcileProofAcceptsReleasedGenerationAndRejectsClaimedRun(t *testing.T) {
	f, m, _, _ := incidentPublishedHold(t)
	source := f.source
	source.ID = uuid.NewString()
	require.NoError(t, f.db.Create(&source).Error)
	log := types.SyncLog{
		ID: uuid.NewString(), DataSourceID: source.ID, TenantID: source.TenantID,
		Status: types.SyncLogStatusRunning, ExecutionGeneration: 5, Trigger: "scheduled",
		StartedAt: time.Now().UTC().Add(-26 * time.Hour),
	}
	require.NoError(t, f.db.Create(&log).Error)
	for _, claimed := range []bool{false, true} {
		require.NoError(t, f.db.Model(&log).Update("execution_claimed", claimed).Error)
		log.ExecutionClaimed = claimed
		require.NoError(t, f.db.Transaction(func(tx *gorm.DB) error {
			hold, err := CheckRestrictedReconcileHold(context.Background(), tx, &source, &log)
			require.NoError(t, err)
			require.Equal(t, !claimed, hold)
			return nil
		}))
	}
	log.ExecutionClaimed = false
	require.NoError(t, f.db.Model(&log).Update("execution_claimed", false).Error)
	require.NoError(t, m.system.c.Client.Set(context.Background(), m.system.c.prefix+"trip",
		"operator_emergency_stop", 0).Err())
	hold, err := CheckRestrictedReconcileHold(context.Background(), f.db, &source, &log)
	require.NoError(t, err)
	require.False(t, hold)
}
