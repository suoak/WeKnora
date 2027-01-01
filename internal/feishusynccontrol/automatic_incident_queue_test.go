package feishusynccontrol

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Fixture-only installation of a policy and immutable receipt for queue tests.
// This deliberately does NOT claim to exercise a signed acknowledge or prove
// runtime permits/publication; no production endpoint can install this state.
func seedRestrictedQueueReceipt(t *testing.T, s *automaticService, state systemServiceState, trip string) string {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, validateSystemSourcePolicy(state))
	raw, err := json.Marshal(state)
	require.NoError(t, err)
	receipt := systemServiceReceipt{
		AllowedSourceIDs: append([]string(nil), state.AllowedSourceIDs...),
		Version:          1, Namespace: state.Namespace,
		Epoch: state.Epoch, RuntimeSHA: state.RuntimeSHA, WorkerValue: state.WorkerValue,
		Phase: "prepared", StateJSON: string(raw), OriginalTrip: "feishu_request_permit_unconfirmed",
		OriginalTripAuditID: "1797847640911-0",
	}
	seedQueueManualAuthorization(t, s, &receipt, state)
	frozen, err := json.Marshal(receipt)
	require.NoError(t, err)
	require.NoError(t, s.db.Create(&types.SystemSetting{
		Key:   systemServiceSetting + ".epoch." + state.Epoch,
		Value: types.JSON(frozen), ValueType: "string", Category: "integration",
	}).Error)
	receipt.Phase = "active"
	active, err := json.Marshal(receipt)
	require.NoError(t, err)
	changed := s.db.Model(&types.SystemSetting{}).
		Where("key=?", systemServiceSetting).Update("value", types.JSON(active))
	require.NoError(t, changed.Error)
	require.EqualValues(t, 1, changed.RowsAffected)
	require.NoError(t, s.c.Client.Set(ctx, s.c.prefix+"system_service", raw, 0).Err())
	if trip == "" {
		require.NoError(t, s.c.Client.Del(ctx, s.c.prefix+"trip").Err())
	} else {
		require.NoError(t, s.c.Client.Set(ctx, s.c.prefix+"trip", trip, 0).Err())
	}
	return string(frozen)
}

func manualQueueState(t *testing.T, s *automaticService, source string) systemServiceState {
	t.Helper()
	state, _, err := s.current(context.Background())
	require.NoError(t, err)
	state.Epoch = uuid.NewString()
	state.Phase, state.CanarySourceID = "canary", source
	state.CanaryRunID, state.CanaryProofSHA256 = "", ""
	state.CanaryStartedMS = time.Now().UnixMilli()
	state.ManualCanaryLocked, state.HoldAfterCanary = true, true
	state.AllowedSourceIDs = []string{source}
	return state
}

func TestManualCanaryActualQueueRejectsCronAndForeignSourceBeforeLog(t *testing.T) {
	f, s, _ := renewableSQLService(t) // Owned Redis/Asynq and private migrated PG fixture.
	state := manualQueueState(t, s, f.source.ID)
	seedRestrictedQueueReceipt(t, s, state, incidentCanaryMarker)
	ctx := context.Background()
	handled, err := s.queueSource(f.userContext(f.viewer), f.source.ID, f.config)
	require.True(t, handled)
	require.NoError(t, err)
	handled, err = QueueScheduledSource(ctx, f.source.ID, f.config)
	require.True(t, handled)
	require.ErrorIs(t, err, ErrNormalQueueStopped, "same-source Cron and reparse share this branch")
	for _, scheduled := range []bool{false, true} {
		_, err = s.queueControlState(ctx, uuid.NewString(), scheduled)
		require.ErrorIs(t, err, ErrNormalQueueStopped)
	}
	var logs int64
	require.NoError(t, f.db.Model(&types.SyncLog{}).Where("data_source_id=?", f.source.ID).Count(&logs).Error)
	require.Zero(t, logs)
	// Queue support cannot open the runtime: this slice intentionally leaves
	// Guard, register and renewal closed for every managed marker.
	require.Error(t, s.c.Guard.Check(ctx))
}

func TestManualCanaryRunReservationUsesRealSyncLogTransactionAndSurvivesTerminalGap(t *testing.T) {
	f, s, _ := renewableSQLService(t)
	state := manualQueueState(t, s, f.source.ID)
	frozen := seedRestrictedQueueReceipt(t, s, state, incidentCanaryMarker)
	ctx := BindAutomaticSyncLogAdmission(f.userContext(f.viewer), f.source.ID, f.config, false)
	logs := repository.NewSyncLogRepository(f.db)
	first := &types.SyncLog{
		DataSourceID: f.source.ID, TenantID: f.tenant.ID,
		Status: types.SyncLogStatusRunning, Trigger: "manual",
	}
	created, err := logs.CreateIfNoRunning(ctx, first)
	require.NoError(t, err)
	require.True(t, created)
	reserved, err := readManualCanaryRun(ctx, f.db, state)
	require.NoError(t, err)
	require.NotNil(t, reserved)
	require.Equal(t, first.ID, reserved.RunID)
	require.Equal(t, f.config, reserved.ConfigSHA256)
	require.True(
		t, types.RetainSyncLogOnEnqueueFailure(ctx, first),
		"uncertain enqueue is lookup-only, never inline claim",
	)
	require.False(
		t, types.RetainSyncLogOnEnqueueFailure(ctx, &types.SyncLog{ID: uuid.NewString(), DataSourceID: f.source.ID}),
	)
	for _, status := range []string{types.SyncLogStatusRunning, types.SyncLogStatusSuccess, types.SyncLogStatusFailed} {
		require.NoError(t, f.db.Model(&types.SyncLog{}).Where("id=?", first.ID).Update("status", status).Error)
		// Re-enter through a fresh legitimate HTTP admission context. The
		// original run may have terminated but the controller has not polled.
		retry := BindAutomaticSyncLogAdmission(f.userContext(f.viewer), f.source.ID, f.config, false)
		next := &types.SyncLog{
			DataSourceID: f.source.ID, TenantID: f.tenant.ID,
			Status: types.SyncLogStatusRunning, Trigger: "manual",
		}
		ok, err := logs.CreateIfNoRunning(retry, next)
		require.False(t, ok)
		var already *CanaryRunReservedError
		require.ErrorAs(t, err, &already)
		require.Equal(t, first.ID, already.SyncLogID)
	}
	var count int64
	require.NoError(t, f.db.Model(&types.SyncLog{}).Where("data_source_id=?", f.source.ID).Count(&count).Error)
	require.EqualValues(t, 1, count)
	var immutable types.SystemSetting
	require.NoError(t, f.db.First(&immutable, "key=?", systemServiceSetting+".epoch."+state.Epoch).Error)
	require.JSONEq(t, frozen, string(immutable.Value), "reservation never mutates immutable epoch")
	require.NoError(t, checkSystemReceipt(ctx, f.db, state), "frozen != expected remains strict and unchanged")
	var persisted types.SyncLog
	require.NoError(t, f.db.First(&persisted, "id=?", first.ID).Error)
	require.False(t, persisted.ExecutionClaimed)
	require.Zero(t, persisted.ExecutionGeneration)
}

func TestManualCanaryTwoRealAdmissionsReserveExactlyOneRun(t *testing.T) {
	f, s, _ := renewableSQLService(t)
	state := manualQueueState(t, s, f.source.ID)
	seedRestrictedQueueReceipt(t, s, state, incidentCanaryMarker)
	logs := repository.NewSyncLogRepository(f.db)
	type result struct {
		created bool
		err     error
		id      string
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	var workers sync.WaitGroup
	for i := 0; i < 2; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			ctx := BindAutomaticSyncLogAdmission(f.userContext(f.viewer), f.source.ID, f.config, false)
			log := &types.SyncLog{
				DataSourceID: f.source.ID, TenantID: f.tenant.ID,
				Status: types.SyncLogStatusRunning, Trigger: "manual",
			}
			created, err := logs.CreateIfNoRunning(ctx, log)
			results <- result{created, err, log.ID}
		}()
	}
	close(start)
	workers.Wait()
	close(results)
	winners := 0
	for result := range results {
		if result.created {
			winners++
			require.NoError(t, result.err)
		} else {
			var already *CanaryRunReservedError
			require.ErrorAs(t, result.err, &already)
		}
	}
	require.Equal(t, 1, winners)
	var count int64
	require.NoError(t, f.db.Model(&types.SyncLog{}).Where("data_source_id=?", f.source.ID).Count(&count).Error)
	require.EqualValues(t, 1, count)
}

func TestManualCanaryTransactionalRecheckRejectsStaleAdmissionAndDocumentReparse(t *testing.T) {
	for _, fault := range []string{"scheduled", "reparse", "paused", "trip", "receipt", "config"} {
		t.Run(fault, func(t *testing.T) {
			f, s, r := renewableSQLService(t)
			state := manualQueueState(t, s, f.source.ID)
			seedRestrictedQueueReceipt(t, s, state, incidentCanaryMarker)
			ctx := f.userContext(f.viewer)
			scheduled := fault == "scheduled"
			if scheduled {
				ctx = context.Background()
			}
			ctx = BindAutomaticSyncLogAdmission(ctx, f.source.ID, f.config, scheduled)
			trigger := "manual"
			switch fault {
			case "reparse":
				trigger = "document_reparse"
			case "paused":
				require.NoError(
					t, f.db.Model(&types.DataSource{}).Where("id=?", f.source.ID).Update("status", "paused").Error,
				)
			case "trip":
				require.NoError(t, r.Set(context.Background(), s.c.prefix+"trip", "new_hard_failure", 0).Err())
			case "receipt":
				require.NoError(t, f.db.Model(&types.SystemSetting{}).Where("key=?", systemServiceSetting).
					Update("value", gorm.Expr("jsonb_set(value,'{phase}','\"prepared\"'::jsonb)")).Error)
			case "config":
				require.NoError(t, f.db.Model(&types.DataSource{}).Where("id=?", f.source.ID).
					Update("config", types.JSON(`{"resource_ids":["changed-root"]}`)).Error)
			}
			log := &types.SyncLog{
				DataSourceID: f.source.ID, TenantID: f.tenant.ID,
				Status: types.SyncLogStatusRunning, Trigger: trigger,
			}
			created, err := repository.NewSyncLogRepository(f.db).CreateIfNoRunning(ctx, log)
			require.Error(t, err)
			require.False(t, created)
			var count int64
			require.NoError(t, f.db.Model(&types.SyncLog{}).Where("data_source_id=?", f.source.ID).Count(&count).Error)
			require.Zero(t, count)
			require.NoError(
				t,
				f.db.Model(&types.SystemSetting{}).Where("key=?", manualCanaryRunKey(state.Epoch)).Count(&count).Error,
			)
			require.Zero(t, count)
		})
	}
}

func TestRestrictedQueueScopeAndMarkerCannotExpand(t *testing.T) {
	target := "44303960-c004-432d-9ec9-3d45d3a5d063"
	state := systemServiceState{Phase: "scoped_normal", AllowedSourceIDs: []string{target}}
	for _, scheduled := range []bool{false, true} {
		require.NoError(t, systemSourceQueuePolicy(state, scopedServiceMarker, target, scheduled))
		require.Error(t, systemSourceQueuePolicy(state, scopedServiceMarker, uuid.NewString(), scheduled))
		for _, trip := range []string{"", incidentCanaryMarker, "operator_emergency_stop", "unknown_failure"} {
			require.Error(t, systemSourceQueuePolicy(state, trip, target, scheduled))
		}
	}
	for _, ids := range [][]string{{}, {target, target}, {"all"}, {strings.ToUpper(target)}, {target, "bad"}} {
		invalid := state
		invalid.AllowedSourceIDs = ids
		require.Error(t, validateSystemSourcePolicy(invalid))
	}
	require.False(t, automaticServiceRecoverableTrip(incidentCanaryMarker))
	require.False(t, automaticServiceRecoverableTrip(scopedServiceMarker))
	require.False(t, automaticServiceRecoverableTrip("feishu_request_permit_unconfirmed"))
}
