package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/feishusynccontrol"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
)

// Native Asynq owns the archive transition. The policy filter protects business
// dead letters, and the source-locked reconciler protects authoritative SQL.
func TestRestrictedArchivedDeliveryPreservesSQLAfterRetryExhaustion(t *testing.T) {
	for _, budget := range []int{0, 5} {
		t.Run(string(rune('0'+budget)), func(t *testing.T) {
			f, _, prefix := incidentHoldFixture(t)
			source := *f.source
			source.ID = uuid.NewString()
			require.NoError(t, f.db.Create(&source).Error)
			old := time.Now().UTC().Add(-26 * time.Hour)
			log := types.SyncLog{
				ID: uuid.NewString(), DataSourceID: source.ID, TenantID: source.TenantID,
				Status: types.SyncLogStatusRunning, Trigger: "scheduled", ExecutionGeneration: 5,
				StartedAt: old, UpdatedAt: old,
			}
			require.NoError(t, f.db.Create(&log).Error)
			payload, err := json.Marshal(types.DataSourceSyncPayload{
				DataSourceID: source.ID, SyncLogID: log.ID, TenantID: source.TenantID, Trigger: log.Trigger,
			})
			require.NoError(t, err)
			before := incidentSQLSnapshot(t, f, source.ID, log.ID)
			remote, tokens := f.remote.Load(), f.tokens.Load()
			var deadLettersBefore int64
			require.NoError(t, f.db.Model(&types.TaskDeadLetter{}).Count(&deadLettersBefore).Error)
			f.incidentRetrySeed.Store(int32(budget))
			f.incidentFastRetry.Store(true)
			f.incidentProcess.Store(true)
			opt := asynq.RedisClientOpt{Network: "unix", Addr: f.incidentSocket}
			client, inspector := asynq.NewClient(opt), asynq.NewInspector(opt)
			t.Cleanup(func() { _ = client.Close(); _ = inspector.Close() })
			id := "restricted-archive-" + uuid.NewString()
			_, err = client.Enqueue(asynq.NewTask(types.TypeDataSourceSync, payload),
				asynq.TaskID(id), asynq.Queue(types.QueueApprovedSync), asynq.MaxRetry(budget))
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				info, lookup := inspector.GetTaskInfo(types.QueueApprovedSync, id)
				return lookup == nil && info.State == asynq.TaskStateArchived && info.Retried == budget
			}, 90*time.Second, 50*time.Millisecond)
			info, err := inspector.GetTaskInfo(types.QueueApprovedSync, id)
			require.NoError(t, err)
			require.Equal(t, payload, info.Payload)
			require.Contains(t, info.LastErr, "automatic_restricted_source_held")
			require.Equal(t, before, incidentSQLSnapshot(t, f, source.ID, log.ID))
			var deadLettersAfter int64
			require.NoError(t, f.db.Model(&types.TaskDeadLetter{}).Count(&deadLettersAfter).Error)
			require.Equal(t, deadLettersBefore, deadLettersAfter)
			probe := &feishusynccontrol.SyncQueueProbe{Client: f.incidentRedis, Inspector: inspector}
			live, err := probe.LiveSyncTasks(context.Background())
			require.NoError(t, err)
			require.False(t, live[types.SyncTaskKey(source.TenantID, source.ID, log.ID)])
			count, err := ReconcileDataSourceSyncs(context.Background(), f.db, probe)
			require.NoError(t, err)
			require.Zero(t, count)
			require.Equal(t, before, incidentSQLSnapshot(t, f, source.ID, log.ID))
			require.Equal(t, remote, f.remote.Load())
			require.Equal(t, tokens, f.tokens.Load())

			// A real hard trip is not a reusable restricted-policy hold.
			require.NoError(t, f.incidentRedis.Set(context.Background(),
				prefix+"trip", "operator_emergency_stop", 0).Err())
			count, err = ReconcileDataSourceSyncs(context.Background(), f.db, probe)
			require.NoError(t, err)
			require.Equal(t, 1, count)
			var terminal types.SyncLog
			require.NoError(t, f.db.First(&terminal, "id=?", log.ID).Error)
			require.Equal(t, types.SyncLogStatusFailed, terminal.Status)
		})
	}
}
