package feishusynccontrol

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/feishusafety"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestRestrictedPolicyWaitRequiresPrivateProofAndDoesNotExpireAfter24Hours(t *testing.T) {
	source := uuid.NewString()
	proof := &restrictedSourceHold{epoch: uuid.NewString(), source: source, run: uuid.NewString()}
	wait := RestrictedSourceWait(proof)
	require.NotNil(t, wait)
	require.Equal(t, RestrictedScopeWaitDelay(source), wait.Delay)
	require.GreaterOrEqual(t, wait.Delay, 5*time.Minute)
	require.Less(t, wait.Delay, 5*time.Minute+5*time.Second)
	require.NotNil(t, RestrictedSourceWait(proof)) // No age/24h escape into SQL finalization.
	for _, genuine := range []error{
		ErrNotReady, ErrRecoveryRejected, errors.New("SQL unavailable"),
		errors.Join(proof, errors.New("Redis unavailable")), errors.Join(ErrRecoveryRejected, proof),
	} {
		require.Nil(t, RestrictedSourceWait(genuine))
	}
	require.Nil(t, RestrictedSourceWait(&restrictedSourceHold{source: source, run: uuid.NewString()}))
}

func TestManualControlledTaskTamperIsRejectedBeforeClaimAndWithoutSQLWrites(t *testing.T) {
	f, m, private, web := prepareIncidentLifecycleTest(t)
	plan, err := m.PlanIncidentAck(web, f.source.ID, f.owner.ID)
	require.NoError(t, err)
	digest, err := RecoveryDigest(plan)
	require.NoError(t, err)
	require.NoError(t, m.AcknowledgeIncident(web, plan,
		incidentApprovalForTest(t, private, m, plan, "feishu_automatic_incident_ack_v1", digest), f.owner.ID))
	require.Eventually(t, func() bool { return m.controller.Step(context.Background()) == nil },
		5*time.Second, 100*time.Millisecond)
	logs := repository.NewSyncLogRepository(f.db)
	log := &types.SyncLog{
		DataSourceID: f.source.ID, TenantID: f.tenant.ID,
		Trigger: "manual", Status: types.SyncLogStatusRunning, StartedAt: time.Now().UTC(),
	}
	created, err := logs.CreateIfNoRunning(
		BindAutomaticSyncLogAdmission(web, f.source.ID, f.config, false), log)
	require.NoError(t, err)
	require.True(t, created)
	work, _, err := PrepareAutomaticSourceExecution(context.Background(), f.source.ID, log.ID, f.tenant.ID)
	require.NoError(t, err)
	var before types.SyncLog
	require.NoError(t, f.db.First(&before, "id=?", log.ID).Error)
	for _, mutation := range []string{"force_full", "reconciliation", "trigger", "max_items"} {
		payload := types.DataSourceSyncPayload{
			DataSourceID: f.source.ID, TenantID: f.tenant.ID,
			SyncLogID: log.ID, Trigger: "manual",
		}
		switch mutation {
		case "force_full":
			payload.ForceFull = true
		case "reconciliation":
			payload.ReconciliationPolicyID = uuid.NewString()
		case "trigger":
			payload.Trigger = "scheduled"
		case "max_items":
			payload.MaxItems = 1
		}
		err := ValidateAutomaticTaskShape(work, payload)
		require.True(t, RejectedAutomaticTaskShape(err), mutation)
		require.Nil(t, RestrictedSourceWait(err), mutation)
		var after types.SyncLog
		require.NoError(t, f.db.First(&after, "id=?", log.ID).Error)
		require.Equal(t, before, after)
		require.False(t, after.ExecutionClaimed)
		require.Zero(t, after.ExecutionGeneration)
	}
}

func TestCanaryHoldNonFailureAuditCannotBeConsumedAsManualAck(t *testing.T) {
	f, m, _, web := incidentPublishedHold(t)
	rows, err := m.controller.Client.XRevRangeN(web, m.controller.prefix+"audit", "+", "-", 10).Result()
	require.NoError(t, err)
	found := false
	for _, row := range rows {
		if row.Values["reason"] == "operator_canary_verified_hold" {
			require.Equal(t, "canary_verified_hold", row.Values["event"])
			found = true
		}
	}
	require.True(t, found)
	_, err = m.PlanIncidentAck(web, f.source.ID, f.owner.ID)
	require.Error(t, err)
	nativeAutomaticStable(t, m.system)
	_, err = m.PlanScopedPromote(web, f.source.ID, f.owner.ID)
	require.NoError(t, err, "the nonfailure hold event must not poison promote evidence")
}

func TestRestrictedHoldAtomicFinalReadRejectsHardTripOrEpochChange(t *testing.T) {
	_, m, _, _ := prepareIncidentLifecycleTest(t)
	ctx := context.Background()
	state := systemServiceState{Epoch: uuid.NewString(), ManualCanaryLocked: true}
	encoded, err := json.Marshal(state)
	require.NoError(t, err)
	raw := string(encoded)
	for _, fault := range []string{"trip", "epoch", "wrong_type"} {
		require.NoError(t, m.controller.Client.Set(ctx, m.controller.prefix+"system_service", raw, 0).Err())
		require.NoError(t, m.controller.Client.Set(ctx, m.controller.prefix+"trip", incidentCanaryMarker, 0).Err())
		switch fault {
		case "trip":
			require.NoError(t, m.controller.Client.Set(ctx, m.controller.prefix+"trip", "real_hard_failure", 0).Err())
		case "epoch":
			require.NoError(t, m.controller.Client.Set(ctx, m.controller.prefix+"system_service", `{}`, 0).Err())
		case "wrong_type":
			require.NoError(t, m.controller.Client.Del(ctx, m.controller.prefix+"trip").Err())
			require.NoError(t, m.controller.Client.HSet(ctx, m.controller.prefix+"trip", "bad", "type").Err())
		}
		err := m.system.holdRestrictedDelivery(ctx, state, raw, uuid.NewString(), uuid.NewString())
		require.Error(t, err)
		require.Equal(t, fault != "wrong_type", IsRestrictedHoldReadConflict(err))
		require.Nil(t, RestrictedSourceWait(err))
	}
}

func TestScopedRestartRequalifiesOnlyOriginalSourceAndNewHardEventStopsIt(t *testing.T) {
	f, m, private, web := incidentPublishedHold(t)
	plan, err := m.PlanScopedPromote(web, f.source.ID, f.owner.ID)
	require.NoError(t, err)
	require.NoError(t, m.PromoteScopedService(web, plan, signScopedForTest(t, m, private, plan), f.owner.ID))
	require.NoError(t, m.controller.Client.Set(web, m.controller.prefix+"membership_revision", "991", 0).Err())
	nativeAutomaticStable(t, m.system)
	m.system.needsCanary = true // Emulate a real qualified restart boundary, not a new permission.
	require.Eventually(t, func() bool { return m.controller.Step(context.Background()) == nil },
		5*time.Second, 100*time.Millisecond)
	state, _, err := m.system.current(context.Background())
	require.NoError(t, err)
	require.NotEqual(t, plan.Epoch, state.Epoch)
	require.Equal(t, "canary", state.Phase)
	require.Equal(t, []string{f.source.ID}, state.AllowedSourceIDs)
	require.Equal(t, "991", state.MembershipRevision)
	require.False(t, state.ManualCanaryLocked)
	require.Error(t, systemSourceQueuePolicy(state, scopedServiceMarker, uuid.NewString(), false))
	require.NoError(t, m.controller.Client.XAdd(web, &redis.XAddArgs{
		Stream: m.controller.prefix + "audit",
		Values: map[string]any{"event": "trip", "reason": "genuine_second_incident"},
	}).Err())
	require.NoError(t, m.controller.Client.Set(web, m.controller.prefix+"trip", "genuine_second_incident", 0).Err())
	require.Error(t, m.controller.Step(context.Background()))
	require.Zero(t, m.controller.Client.Exists(web, m.controller.Guard.PermitKey()).Val())
	require.Equal(t, "genuine_second_incident", m.controller.Client.Get(web, m.controller.prefix+"trip").Val())
}

func TestScopedNormalGuardCheckAndBudgetAllowOnlyTargetSource(t *testing.T) {
	f, m, private, web := incidentPublishedHold(t)
	plan, err := m.PlanScopedPromote(web, f.source.ID, f.owner.ID)
	require.NoError(t, err)
	require.NoError(t, m.PromoteScopedService(web, plan, signScopedForTest(t, m, private, plan), f.owner.ID))
	ctx := context.Background()
	nativeAutomaticStable(t, m.system)
	require.Eventually(t, func() bool { return m.controller.Step(ctx) == nil }, 5*time.Second, 100*time.Millisecond)
	logs := repository.NewSyncLogRepository(f.db)
	executionRepo := logs.(interfaces.SyncExecutionRepository)
	log := &types.SyncLog{
		DataSourceID: f.source.ID, TenantID: f.tenant.ID,
		Trigger: "schedule", Status: types.SyncLogStatusRunning, StartedAt: time.Now().UTC(),
	}
	created, err := logs.CreateIfNoRunning(
		BindAutomaticSyncLogAdmission(ctx, f.source.ID, f.config, true), log,
	)
	require.NoError(t, err)
	require.True(t, created)
	work, handled, err := PrepareAutomaticSourceExecution(ctx, f.source.ID, log.ID, f.tenant.ID)
	require.NoError(t, err)
	require.True(t, handled)
	owner, claimed, err := executionRepo.ClaimExecution(work, f.source.ID, log.ID, f.tenant.ID)
	require.NoError(t, err)
	require.True(t, claimed)
	work = types.WithSyncExecution(work, owner)
	work = feishusafety.WithRecoveryExecution(work, f.config, log.ID, owner.Generation)
	work, err = m.system.bindSource(work, f.source.ID, f.config)
	require.NoError(t, err)
	work = feishusafety.WithScope(work, f.source.ID)
	require.NoError(t, m.controller.Guard.Check(work))
	foreign := feishusafety.WithScope(work, uuid.NewString())
	require.ErrorIs(t, m.controller.Guard.Check(foreign), feishusafety.ErrSourceAdmissionChanged)
	// Active concurrent claim in scoped_normal: Prepare->bindSource->authority
	// reaches SQL ClaimExecution, which atomically deduplicates without gen++.
	activeWork, activeHandled, err := PrepareAutomaticSourceExecution(ctx, f.source.ID, log.ID, f.tenant.ID)
	require.NoError(t, err)
	require.True(t, activeHandled)
	require.Error(
		t,
		m.controller.Guard.Check(feishusafety.WithScope(activeWork, f.source.ID)),
		"pre-Claim continuation carries gen=0 and must never pass outbound Guard",
	)
	_, dupClaimed, err := executionRepo.ClaimExecution(activeWork, f.source.ID, log.ID, f.tenant.ID)
	require.NoError(t, err)
	require.False(t, dupClaimed, "active concurrent claim must be deduplicated by SQL Claim")
	// Stale claimed gen=1: Prepare->bindSource->authority->SQL Claim reclaims gen=2.
	stale := time.Now().Add(-2 * types.SyncExecutionStaleAfter).UTC()
	require.NoError(t, f.db.Model(&types.SyncLog{}).Where("id=?", log.ID).Update("updated_at", stale).Error)
	reclaimWork, reclaimedHandled, err := PrepareAutomaticSourceExecution(ctx, f.source.ID, log.ID, f.tenant.ID)
	require.NoError(t, err)
	require.True(t, reclaimedHandled)
	_, hasPreclaimExec := types.SyncExecutionFromContext(reclaimWork)
	require.False(t, hasPreclaimExec, "Prepare must not forge a SyncExecution before Claim")
	require.Error(
		t,
		m.controller.Guard.Check(feishusafety.WithScope(reclaimWork, f.source.ID)),
		"unclaimed stale continuation must remain outbound closed until Claim returns gen=2",
	)
	reclaimedOwner, reclaimed, err := executionRepo.ClaimExecution(reclaimWork, f.source.ID, log.ID, f.tenant.ID)
	require.NoError(t, err)
	require.True(t, reclaimed)
	require.EqualValues(t, 2, reclaimedOwner.Generation)
	gen2Work := types.WithSyncExecution(reclaimWork, reclaimedOwner)
	gen2Work = feishusafety.WithRecoveryExecution(gen2Work, f.config, log.ID, reclaimedOwner.Generation)
	gen2Work, err = m.system.bindSource(gen2Work, f.source.ID, f.config)
	require.NoError(t, err)
	gen2Work = feishusafety.WithScope(gen2Work, f.source.ID)
	require.NoError(t, m.controller.Guard.Check(gen2Work))
	// Refusal matrix on the same Prepare->authority path: HTTP principal, wrong run,
	// foreign source, paused target, revoked target must all be refused.
	_, _, err = PrepareAutomaticSourceExecution(web, f.source.ID, log.ID, f.tenant.ID)
	require.ErrorIs(t, err, ErrRecoveryRejected)
	_, _, err = PrepareAutomaticSourceExecution(ctx, f.source.ID, uuid.NewString(), f.tenant.ID)
	require.Error(t, err)
	foreignDS := f.source
	foreignDS.ID = uuid.NewString()
	require.NoError(t, f.db.Create(&foreignDS).Error)
	foreignLog := types.SyncLog{
		ID: uuid.NewString(), DataSourceID: foreignDS.ID, TenantID: f.tenant.ID,
		Trigger: "schedule", Status: types.SyncLogStatusRunning,
		ExecutionClaimed: true, ExecutionGeneration: 1,
		StartedAt: stale, UpdatedAt: stale,
	}
	require.NoError(t, f.db.Create(&foreignLog).Error)
	_, _, err = PrepareAutomaticSourceExecution(ctx, foreignDS.ID, foreignLog.ID, f.tenant.ID)
	require.ErrorIs(t, err, ErrRecoveryRejected)
	require.NoError(
		t,
		f.db.Model(&types.DataSource{}).Where("id=?", f.source.ID).
			Update("status", types.DataSourceStatusPaused).Error,
	)
	_, _, err = PrepareAutomaticSourceExecution(ctx, f.source.ID, log.ID, f.tenant.ID)
	require.ErrorIs(t, err, ErrRecoveryRejected)
	require.NoError(
		t, f.db.Model(&types.DataSource{}).Where("id=?", f.source.ID).Updates(map[string]any{
			"status": types.DataSourceStatusActive, "legacy_access_state": "revoked",
		}).Error,
	)
	_, _, err = PrepareAutomaticSourceExecution(ctx, f.source.ID, log.ID, f.tenant.ID)
	require.Error(t, err)
}

func TestRealPublicationVerifiedHoldNativeAsynqDelaysForeignAndHardCloseRefuses(t *testing.T) {
	// Real Begin->Prepare->Publish->WriteExecution->advanceCanary witness; never synthetic.
	f, m, _, web := incidentPublishedHold(t)
	ctx := context.Background()
	foreign := f.source
	foreign.ID = uuid.NewString()
	require.NoError(t, f.db.Create(&foreign).Error)
	old := time.Now().Add(-26 * time.Hour).UTC()
	foreignLog := types.SyncLog{
		ID: uuid.NewString(), DataSourceID: foreign.ID, TenantID: f.tenant.ID,
		Status: types.SyncLogStatusRunning, Trigger: "scheduled", StartedAt: old, UpdatedAt: old,
	}
	require.NoError(t, f.db.Create(&foreignLog).Error)
	oldTargetLog := types.SyncLog{
		ID: uuid.NewString(), DataSourceID: f.source.ID, TenantID: f.tenant.ID,
		Status: types.SyncLogStatusRunning, Trigger: "schedule", StartedAt: old, UpdatedAt: old,
	}
	require.NoError(t, f.db.Create(&oldTargetLog).Error)
	sqlSnapshot := func(sourceID, logID string) [2]string {
		var out [2]string
		require.NoError(t, f.db.Raw("SELECT to_jsonb(d)::text FROM data_sources d WHERE id=?", sourceID).
			Scan(&out[0]).Error)
		require.NoError(t, f.db.Raw("SELECT to_jsonb(s)::text FROM sync_logs s WHERE id=?", logID).
			Scan(&out[1]).Error)
		return out
	}
	foreignBefore := sqlSnapshot(foreign.ID, foreignLog.ID)
	targetBefore := sqlSnapshot(f.source.ID, oldTargetLog.ID)
	redisOpts := m.controller.Client.(*redis.Client).Options()
	opt := asynq.RedisClientOpt{Network: redisOpts.Network, Addr: redisOpts.Addr}
	queue := "verified_hold_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	srv := asynq.NewServer(opt, asynq.Config{
		Concurrency:       1,
		Queues:            map[string]int{queue: 1},
		ShutdownTimeout:   time.Second,
		TaskCheckInterval: 10 * time.Millisecond,
		IsFailure: func(err error) bool {
			var wait *AutomaticSourceWait
			return err != nil && !errors.As(err, &wait)
		},
		RetryDelayFunc: func(n int, err error, task *asynq.Task) time.Duration {
			var wait *AutomaticSourceWait
			if errors.As(err, &wait) {
				return wait.Delay
			}
			return asynq.DefaultRetryDelayFunc(n, err, task)
		},
	})
	require.NoError(t, srv.Start(asynq.HandlerFunc(func(callCtx context.Context, task *asynq.Task) error {
		var p types.DataSourceSyncPayload
		if err := json.Unmarshal(task.Payload(), &p); err != nil {
			return err
		}
		_, _, err := PrepareAutomaticSourceExecution(callCtx, p.DataSourceID, p.SyncLogID, p.TenantID)
		if held := RestrictedSourceWait(err); held != nil {
			return held
		}
		return err
	})))
	t.Cleanup(srv.Shutdown)
	client := asynq.NewClient(opt)
	inspector := asynq.NewInspector(opt)
	t.Cleanup(func() { _ = client.Close(); _ = inspector.Close() })
	for _, tc := range []struct {
		sourceID, logID, trigger string
	}{
		{foreign.ID, foreignLog.ID, "scheduled"},
		{f.source.ID, oldTargetLog.ID, "schedule"},
	} {
		raw, err := json.Marshal(types.DataSourceSyncPayload{
			DataSourceID: tc.sourceID, TenantID: f.tenant.ID, SyncLogID: tc.logID, Trigger: tc.trigger,
		})
		require.NoError(t, err)
		taskID := "real-hold-" + uuid.NewString()
		_, err = client.Enqueue(
			asynq.NewTask(types.TypeDataSourceSync, raw),
			asynq.Queue(queue), asynq.TaskID(taskID), asynq.MaxRetry(5),
		)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			info, readErr := inspector.GetTaskInfo(queue, taskID)
			return readErr == nil && info.State == asynq.TaskStateRetry && info.Retried == 0 && info.MaxRetry == 5
		}, 8*time.Second, 30*time.Millisecond)
	}
	require.Equal(t, foreignBefore, sqlSnapshot(foreign.ID, foreignLog.ID))
	require.Equal(t, targetBefore, sqlSnapshot(f.source.ID, oldTargetLog.ID))
	for _, hardTrip := range []string{"operator_manual_canary_closed", "operator_emergency_stop"} {
		require.NoError(t, m.controller.Client.Set(web, m.controller.prefix+"trip", hardTrip, 0).Err())
		_, _, err := PrepareAutomaticSourceExecution(ctx, foreign.ID, foreignLog.ID, f.tenant.ID)
		require.Error(t, err)
		require.Nil(t, RestrictedSourceWait(err), hardTrip)
	}
}

func TestScopedRestartPreparedSplitSupersedesOnSecondRestartAndFencesLateOldCAS(t *testing.T) {
	f, m, private, web := incidentPublishedHold(t)
	plan, err := m.PlanScopedPromote(web, f.source.ID, f.owner.ID)
	require.NoError(t, err)
	require.NoError(t, m.PromoteScopedService(web, plan, signScopedForTest(t, m, private, plan), f.owner.ID))
	ctx := context.Background()
	promoteReceipt, err := readSystemReceipt(ctx, f.db)
	require.NoError(t, err)
	hook := &failOneIncidentCASHook{}
	hook.fail.Store(true)
	m.controller.Client.(*redis.Client).AddHook(hook)
	// First restart prepares scoped_restart in SQL, then fails before Redis CAS.
	require.NoError(t, m.controller.Client.Set(web, m.controller.prefix+"membership_revision", "901", 0).Err())
	nativeAutomaticStable(t, m.system)
	m.system.needsCanary = true
	require.Error(t, m.controller.Step(ctx))
	oldPrepared, err := readSystemReceipt(ctx, f.db)
	require.NoError(t, err)
	require.Equal(t, "prepared", oldPrepared.Phase)
	require.Equal(t, "scoped_restart", oldPrepared.IncidentOperation)
	require.Equal(t, promoteReceipt.Epoch, oldPrepared.PriorPolicyEpoch)
	var frozenOld types.SystemSetting
	require.NoError(t, f.db.First(&frozenOld, "key=?", systemServiceSetting+".epoch."+oldPrepared.Epoch).Error)
	// Second restart changes incarnation and membership revision before oldPrepared completes.
	m.controller.incarnation = uuid.NewString()
	require.NoError(
		t, m.controller.Client.Del(ctx, m.controller.prefix+"workers", m.controller.prefix+"admitted").Err(),
	)
	require.NoError(t, m.controller.Client.Set(web, m.controller.prefix+"membership_revision", "902", 0).Err())
	nativeAutomaticStable(t, m.system)
	lateBlocked := false
	hook.afterRetirement = func(probe context.Context) {
		proof, readErr := m.system.health(probe)
		require.NoError(t, readErr)
		casErr := m.system.commitPreparedIncidentReceipt(probe, proof, oldPrepared)
		require.ErrorContains(t, casErr, "SYSTEM_COMMIT_REFERENCE_EXISTS")
		require.Equal(t, oldPrepared.PriorStateJSON,
			m.controller.Client.Get(probe, m.controller.prefix+"system_service").Val())
		lateBlocked = true
	}
	require.NoError(t, m.controller.Step(ctx))
	require.True(t, lateBlocked)
	active, err := readSystemReceipt(ctx, f.db)
	require.NoError(t, err)
	require.Equal(t, "active", active.Phase)
	require.Equal(t, "scoped_restart", active.IncidentOperation)
	require.NotEqual(t, oldPrepared.Epoch, active.Epoch)
	require.Equal(t, promoteReceipt.Epoch, active.PriorPolicyEpoch)
	require.Equal(t, []string{f.source.ID}, active.AllowedSourceIDs)
	retired := m.controller.Client.Get(ctx, m.controller.prefix+"system_commit:"+oldPrepared.Epoch).Val()
	require.True(t, strings.HasPrefix(retired, "retired:"))
	var frozenAfter types.SystemSetting
	require.NoError(t, f.db.First(&frozenAfter, "key=?", frozenOld.Key).Error)
	require.Equal(t, frozenOld.Value, frozenAfter.Value)
	// Also verify SQL-ack failure after Redis commit completes via lookup without CAS replay.
	var failAck atomic.Bool
	failAck.Store(true)
	const cb = "test:fail_scoped_restart_ack"
	require.NoError(t, f.db.Callback().Update().Before("gorm:update").Register(cb, func(tx *gorm.DB) {
		if values, ok := tx.Statement.Dest.(map[string]interface{}); ok {
			if raw, ok := values["value"].(types.JSON); ok &&
				strings.Contains(string(raw), `"phase":"active"`) &&
				strings.Contains(string(raw), `"incident_operation":"scoped_restart"`) &&
				failAck.CompareAndSwap(true, false) {
				_ = tx.AddError(errors.New("controlled scoped_restart SQL ack failure"))
			}
		}
	}))
	t.Cleanup(func() { require.NoError(t, f.db.Callback().Update().Remove(cb)) })
	require.NoError(t, m.controller.Client.Set(web, m.controller.prefix+"membership_revision", "904", 0).Err())
	nativeAutomaticStable(t, m.system)
	require.Error(t, m.controller.Step(ctx))
	pendingAck, err := readSystemReceipt(ctx, f.db)
	require.NoError(t, err)
	require.Equal(t, "prepared", pendingAck.Phase)
	commitRef := m.controller.Client.Get(ctx, m.controller.prefix+"system_commit:"+pendingAck.Epoch).Val()
	require.NotEmpty(t, commitRef)
	require.NoError(t, m.controller.Step(ctx))
	recovered, err := readSystemReceipt(ctx, f.db)
	require.NoError(t, err)
	require.Equal(t, "active", recovered.Phase)
	require.Equal(t, pendingAck.Epoch, recovered.Epoch)
	require.Equal(
		t, commitRef, m.controller.Client.Get(ctx, m.controller.prefix+"system_commit:"+pendingAck.Epoch).Val(),
	)
}
