package feishusynccontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestArchivedHeldTaskPublicRecoveryPreservesOriginalAndClaimsOnce(t *testing.T) {
	for _, budget := range []int{0, 5} {
		t.Run(fmt.Sprint(budget), func(t *testing.T) { archivedHeldTaskPublicRecovery(t, budget) })
	}
}

func archivedHeldTaskPublicRecovery(t *testing.T, budget int) {
	t.Helper()
	var db *gorm.DB
	var claimed atomic.Int32
	var retrySeed atomic.Int32
	retrySeed.Store(int32(budget))
	handler := asynq.HandlerFunc(func(ctx context.Context, task *asynq.Task) error {
		if retrySeed.Load() > 0 {
			retrySeed.Add(-1)
			return errors.New("synthetic ordinary failure to exhaust native retry budget")
		}
		var payload types.DataSourceSyncPayload
		if err := json.Unmarshal(task.Payload(), &payload); err != nil {
			return err
		}
		work, _, err := PrepareAutomaticSourceExecution(ctx, payload.DataSourceID, payload.SyncLogID, payload.TenantID)
		if err != nil {
			if wait := RestrictedSourceWait(err); wait != nil {
				return wait
			}
			return err
		}
		repo := repository.NewSyncLogRepository(db).(interfaces.SyncExecutionRepository)
		_, accepted, err := repo.ClaimExecution(work, payload.DataSourceID, payload.SyncLogID, payload.TenantID)
		if accepted {
			claimed.Add(1)
		}
		return err // SQL admission test only: no remote Fetch or publication is claimed.
	})
	f, m, private, web := incidentPublishedHold(t, nativeImmediateRetryHandler{Handler: handler})
	db = f.db
	old := time.Now().UTC().Add(-26 * time.Hour)
	log := types.SyncLog{
		ID: uuid.NewString(), DataSourceID: f.source.ID, TenantID: f.tenant.ID,
		Status: types.SyncLogStatusRunning, ExecutionGeneration: 5, Trigger: "scheduled",
		StartedAt: old, UpdatedAt: old,
	}
	require.NoError(t, db.Create(&log).Error)
	payload, err := json.Marshal(types.DataSourceSyncPayload{
		TenantID:     f.tenant.ID,
		DataSourceID: f.source.ID, SyncLogID: log.ID, Trigger: log.Trigger,
	})
	require.NoError(t, err)
	raw := m.system.c.Client
	// Match production's wrapped control client before starting its sole
	// serialized monitor. Keep the worker lease and 750ms permit alive while
	// native Asynq schedules ordinary retries and the recovered delivery.
	wrapped, transport := NewControlClient(raw.(*redis.Client))
	require.NotNil(t, wrapped)
	require.NotNil(t, transport)
	m.system.c.Client = wrapped
	var eventMu sync.Mutex
	var events []Event
	audit := m.system.c.Audit
	m.system.c.Audit = func(event Event) error {
		if event.Kind == "archived_held_task_recovery" {
			eventMu.Lock()
			events = append(events, event)
			eventMu.Unlock()
		}
		return audit(event)
	}
	monitorCtx, cancelMonitor := context.WithCancel(context.Background())
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		m.controller.Run(monitorCtx)
	}()
	t.Cleanup(func() {
		cancelMonitor()
		<-monitorDone
		m.system.c.Audit = audit
		m.system.c.Client = raw
		_ = wrapped.Close()
	})
	client := asynq.NewClientFromRedisClient(raw)
	inspector := asynq.NewInspectorFromRedisClient(raw)
	id := "original-held-" + uuid.NewString()
	queue := types.QueueApprovedSync
	if budget == 5 {
		queue = types.QueueSync
	}
	_, err = client.Enqueue(asynq.NewTask(types.TypeDataSourceSync, payload), asynq.TaskID(id),
		asynq.Queue(queue), asynq.MaxRetry(budget), asynq.Retention(time.Minute))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		info, read := inspector.GetTaskInfo(queue, id)
		return read == nil && info.State == asynq.TaskStateArchived && info.Retried == budget
	}, 90*time.Second, 20*time.Millisecond)
	before, err := inspector.GetTaskInfo(queue, id)
	require.NoError(t, err)
	request := ArchivedHeldTask{
		Queue: before.Queue, TaskID: id, SourceID: f.source.ID,
		RunID: log.ID, TenantID: f.tenant.ID, LastFailedAt: before.LastFailedAt,
	}
	require.Error(t, m.RecoverArchivedHeldTask(web, f.owner.ID, request), "verified hold is not scoped promote")
	require.Zero(t, claimed.Load())
	plan, err := m.PlanScopedPromote(web, f.source.ID, f.owner.ID)
	require.NoError(t, err)
	require.NoError(t, m.PromoteScopedService(web, plan, signScopedForTest(t, m, private, plan), f.owner.ID))
	require.Eventually(t, func() bool {
		return raw.Exists(context.Background(), m.controller.Guard.PermitKey()).Val() == 1
	}, 5*time.Second, 20*time.Millisecond, "the real scoped controller must renew before redelivery")
	require.NoError(t, m.RecoverArchivedHeldTask(web, f.owner.ID, request))
	require.Eventually(t, func() bool {
		info, read := inspector.GetTaskInfo(request.Queue, id)
		return read == nil && info.State == asynq.TaskStateCompleted
	}, 8*time.Second, 20*time.Millisecond)
	after, err := inspector.GetTaskInfo(request.Queue, id)
	require.NoError(t, err)
	require.Equal(t, before.ID, after.ID)
	require.Equal(t, before.Payload, after.Payload)
	require.Equal(t, before.MaxRetry, after.MaxRetry)
	require.Equal(t, before.Retried, after.Retried)
	require.EqualValues(t, 1, claimed.Load())
	eventMu.Lock()
	recorded := append([]Event(nil), events...)
	eventMu.Unlock()
	require.Len(t, recorded, 2)
	require.Contains(t, recorded[0].Reason, `"outcome":"requested"`)
	require.Contains(t, recorded[1].Reason, `"outcome":"queued"`)
	require.Error(t, m.RecoverArchivedHeldTask(web, f.owner.ID, request), "an already-run task is never reissued")
	require.EqualValues(t, 1, claimed.Load())
}

type archivedInspectorFault struct {
	info        *asynq.TaskInfo
	reads, runs int
	fault       string
}

func (f *archivedInspectorFault) GetTaskInfo(string, string) (*asynq.TaskInfo, error) {
	f.reads++
	if f.fault == "missing" {
		return nil, asynq.ErrTaskNotFound
	}
	if f.fault == "redis_error" {
		return nil, errors.New("synthetic inspector connection unavailable")
	}
	observed := *f.info
	if f.fault == "changed_time" && f.reads == 2 {
		observed.LastFailedAt = observed.LastFailedAt.Add(time.Second)
	}
	return &observed, nil
}

func (f *archivedInspectorFault) RunTask(string, string) error {
	f.runs++
	if f.fault == "post_audit_error" {
		return nil
	}
	return errors.New("synthetic lost RunTask response; may already be queued")
}

func TestArchivedHeldTaskRejectionAndLostResponseNeverReissue(t *testing.T) {
	f, m, private, web := incidentPublishedHold(t)
	plan, err := m.PlanScopedPromote(web, f.source.ID, f.owner.ID)
	require.NoError(t, err)
	require.NoError(t, m.PromoteScopedService(web, plan, signScopedForTest(t, m, private, plan), f.owner.ID))
	old := time.Now().UTC().Add(-26 * time.Hour)
	log := types.SyncLog{
		ID: uuid.NewString(), DataSourceID: f.source.ID, TenantID: f.tenant.ID,
		Status: types.SyncLogStatusRunning, ExecutionGeneration: 5, Trigger: "scheduled",
		StartedAt: old, UpdatedAt: old,
	}
	require.NoError(t, f.db.Create(&log).Error)
	payload, err := json.Marshal(types.DataSourceSyncPayload{
		TenantID:     f.tenant.ID,
		DataSourceID: f.source.ID, SyncLogID: log.ID, Trigger: log.Trigger,
	})
	require.NoError(t, err)
	failed := time.Now().UTC().Truncate(time.Second)
	request := ArchivedHeldTask{
		Queue: types.QueueApprovedSync, TaskID: "reviewed-original-task",
		SourceID: f.source.ID, RunID: log.ID, TenantID: f.tenant.ID, LastFailedAt: failed,
	}
	for _, name := range []string{
		"missing", "redis_error", "changed_time", "last_error", "payload",
		"paused", "revoked", "tenant", "stale_failure_pin", "lost_reply", "audit_error", "post_audit_error",
	} {
		t.Run(name, func(t *testing.T) {
			info := &asynq.TaskInfo{
				ID: request.TaskID, Queue: request.Queue, Type: types.TypeDataSourceSync,
				Payload: payload, State: asynq.TaskStateArchived, MaxRetry: 5, Retried: 5,
				LastErr: (&AutomaticSourceWait{Cause: &restrictedSourceHold{}}).Error(), LastFailedAt: failed,
			}
			probe := &archivedInspectorFault{info: info, fault: name}
			call := request
			audit := m.system.c.Audit
			defer func() {
				m.system.c.Audit = audit
				require.NoError(t, f.db.Model(&types.DataSource{}).Where("id=?", f.source.ID).
					Update("status", f.source.Status).Error)
				require.NoError(t, f.db.Model(&types.User{}).Where("id=?", f.owner.ID).
					Update("is_active", true).Error)
			}()
			switch name {
			case "last_error":
				info.LastErr = "ordinary failure"
			case "payload":
				info.Payload = []byte(`{"tenant_id":999}`)
			case "paused":
				require.NoError(t, f.db.Model(&types.DataSource{}).Where("id=?", f.source.ID).
					Update("status", types.DataSourceStatusPaused).Error)
			case "revoked":
				require.NoError(t, f.db.Model(&types.User{}).Where("id=?", f.owner.ID).Update("is_active", false).Error)
			case "tenant":
				call.TenantID++
			case "stale_failure_pin":
				call.LastFailedAt = failed.Add(-time.Second)
			case "audit_error":
				m.system.c.Audit = func(Event) error { return errors.New("synthetic unavailable audit") }
			case "post_audit_error":
				m.system.c.Audit = func(event Event) error {
					if event.Kind == "archived_held_task_recovery" &&
						bytes.Contains([]byte(event.Reason), []byte(`"outcome":"queued"`)) {
						return errors.New("synthetic post-issue audit failure")
					}
					return audit(event)
				}
			}
			err := m.recoverArchivedHeldTask(web, f.owner.ID, call, probe)
			require.Error(t, err)
			wantRuns := 0
			if name == "lost_reply" || name == "post_audit_error" {
				wantRuns = 1
				require.ErrorIs(t, err, ErrArchivedHeldTaskLookupRequired)
			}
			require.Equal(t, wantRuns, probe.runs)
			var retained types.SyncLog
			require.NoError(t, f.db.First(&retained, "id=?", log.ID).Error)
			require.Equal(t, log.Status, retained.Status)
			require.Equal(t, log.ExecutionGeneration, retained.ExecutionGeneration)
		})
	}
	for _, queue := range []string{"general", "", "sync:unexpected"} {
		invalid := request
		invalid.Queue = queue
		require.ErrorIs(t, m.RecoverArchivedHeldTask(web, f.owner.ID, invalid), ErrRecoveryRejected)
	}
	require.Error(t, m.RecoverArchivedHeldTask(context.Background(), f.owner.ID, request))
}
