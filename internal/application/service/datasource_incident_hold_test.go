package service

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/feishusafety"
	"github.com/Tencent/WeKnora/internal/feishusynccontrol"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Real ProcessSync, migrated private PG, native owned Redis/Asynq. Only remote
// Feishu responses and the historical latch are synthetic. No enterprise data.
func incidentHoldFixture(t *testing.T) (*workerSourceIdentityFixture, context.Context, string) {
	t.Helper()
	f, web, prefix, _ := incidentHoldFixtureWithModel(t, false)
	return f, web, prefix
}

func incidentHoldFixtureWithModel(
	t *testing.T, attachEmbedding bool,
) (*workerSourceIdentityFixture, context.Context, string, string) {
	t.Helper()
	f := newWorkerSourceIdentityFixture(t)
	const target = "44303960-c004-432d-9ec9-3d45d3a5d063"
	require.NoError(t, f.db.Model(&types.DataSource{}).Where("id=?", f.source.ID).Update("id", target).Error)
	f.source.ID = target // Empty synthetic source only; never rebind a corpus.
	require.NoError(t, f.db.Model(&types.User{}).Where("id=?", f.user.ID).Update("is_system_admin", true).Error)
	require.NoError(t, f.db.Model(&types.TenantMember{}).
		Where("tenant_id=? AND user_id=?", f.user.TenantID, f.user.ID).
		Update("role", types.TenantRoleOwner).Error)
	web := types.WithCaller(context.Background(), types.Caller{
		TenantID: f.user.TenantID, UserID: f.user.ID, Role: types.TenantRoleOwner,
	})
	web = context.WithValue(web, types.UserIDContextKey, f.user.ID)
	web = types.WithPrincipal(web, types.Principal{Type: types.PrincipalWebUser, ID: f.user.ID})
	web = context.WithValue(web, types.SystemAdminContextKey, true)
	modelID := ""
	if attachEmbedding {
		model := types.Model{
			ID: uuid.NewString(), TenantID: f.source.TenantID,
			Name: "synthetic-service-hold-vector", Type: types.ModelTypeEmbedding,
		}
		require.NoError(t, f.db.Create(&model).Error)
		require.NoError(
			t,
			f.db.WithContext(web).Model(&types.KnowledgeBase{}).
				Where("id=?", f.source.KnowledgeBaseID).
				Update("embedding_model_id", model.ID).Error,
		)
		index := "svc_hold_hnsw3_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		require.NoError(t, f.db.Exec("CREATE INDEX "+index+" ON embeddings USING hnsw "+
			"((embedding::halfvec(3)) halfvec_cosine_ops) WHERE dimension=3").Error)
		t.Cleanup(func() { require.NoError(t, f.db.Exec("DROP INDEX IF EXISTS "+index).Error) })
		modelID = model.ID
	}
	public, private, err := ed25519.GenerateKey(rand.Reader) // Test-only, never an operational key.
	require.NoError(t, err)
	require.NoError(t, f.incidentManager.ConfigureAutomaticIncidentKey(public))
	key := f.guard.PermitKey()
	require.Greater(t, len(key), len("permit"))
	require.Equal(t, "permit", key[len(key)-len("permit"):])
	prefix := key[:len(key)-len("permit")]
	r := f.incidentRedis
	require.NoError(t, r.Set(web, prefix+"trip", "feishu_request_permit_unconfirmed", 0).Err())
	require.NoError(t, r.XAdd(web, &redis.XAddArgs{
		Stream: prefix + "audit",
		Values: map[string]any{"event": "trip", "reason": "feishu_request_permit_unconfirmed"},
	}).Err())
	require.Eventually(t, func() bool { return r.Exists(web, f.guard.PermitKey()).Val() == 0 },
		5*time.Second, 50*time.Millisecond)
	var plan feishusynccontrol.IncidentAckPlan
	require.Eventually(t, func() bool {
		plan, err = f.incidentManager.PlanIncidentAck(web, target, f.user.ID)
		return err == nil
	}, 8*time.Second, 100*time.Millisecond)
	digest, err := feishusynccontrol.RecoveryDigest(plan)
	require.NoError(t, err)
	hash := sha256.Sum256([]byte("synthetic-acceptance-record"))
	approval := feishusynccontrol.AutomaticIncidentApproval{
		Version: 1,
		Domain:  "feishu_automatic_incident_ack_v1", KeyID: plan.ApprovalKeyID,
		PlanSHA256: digest, ActorID: f.user.ID, Reference: "isolated-process-hold",
		EvidenceSHA256: hex.EncodeToString(hash[:]), ExpiresMS: plan.ExpiresMS,
	}
	typed, err := json.Marshal(approval)
	require.NoError(t, err)
	var sorted map[string]any
	decoder := json.NewDecoder(bytes.NewReader(typed))
	decoder.UseNumber()
	require.NoError(t, decoder.Decode(&sorted))
	canonical, err := json.Marshal(sorted) // Cross-language fixed vectors are tested independently in r1.
	require.NoError(t, err)
	approval.Signature = hex.EncodeToString(ed25519.Sign(private, canonical))
	require.NoError(t, f.incidentManager.AcknowledgeIncident(web, plan, approval, f.user.ID))
	require.Eventually(t, func() bool { return r.Exists(web, f.guard.PermitKey()).Val() == 1 },
		5*time.Second, 50*time.Millisecond)
	return f, web, prefix, modelID
}

func incidentSQLSnapshot(t *testing.T, f *workerSourceIdentityFixture, source, run string) [2]string {
	t.Helper()
	var result [2]string
	require.NoError(t, f.db.Raw("SELECT to_jsonb(d)::text FROM data_sources d WHERE id=?", source).
		Scan(&result[0]).Error)
	require.NoError(t, f.db.Raw("SELECT to_jsonb(s)::text FROM sync_logs s WHERE id=?", run).
		Scan(&result[1]).Error)
	return result
}

// Admission commits the SQL reservation before the monitor observes it. Wait
// for that real observation, rather than racing its one-time root CAS with
// the first worker registration. This performs no claim or binding write.
func incidentWaitReservedRun(t *testing.T, f *workerSourceIdentityFixture, run string) {
	t.Helper()
	var lastErr error
	observed := assert.Eventually(t, func() bool {
		key := strings.TrimSuffix(f.guard.PermitKey(), "permit") + "system_service"
		raw, err := f.incidentRedis.Get(context.Background(), key).Bytes()
		lastErr = err
		var state struct {
			CanaryRunID string `json:"canary_run_id"`
		}
		return err == nil && json.Unmarshal(raw, &state) == nil && state.CanaryRunID == run
	}, 5*time.Second, 20*time.Millisecond, "monitor did not observe reserved run %s", run)
	if !observed {
		require.NoError(t, lastErr)
		t.FailNow()
	}
}

// Re-reads only on the controller's classified final-CAS read conflict, never
// on a hard trip, permission revocation or unknown error, proving zero SQL,
// claim or remote side effects on every attempt.
func incidentProcessExpectHold(
	t *testing.T, f *workerSourceIdentityFixture, sourceID, logID string,
	before [2]string, task *asynq.Task,
) *feishusynccontrol.AutomaticSourceWait {
	t.Helper()
	remoteBefore, tokensBefore := f.remote.Load(), f.tokens.Load()
	var held *feishusynccontrol.AutomaticSourceWait
	var err error
	for range 5 {
		err = f.svc.ProcessSync(context.Background(), task)
		require.Equal(t, before, incidentSQLSnapshot(t, f, sourceID, logID))
		require.Equal(t, remoteBefore, f.remote.Load())
		require.Equal(t, tokensBefore, f.tokens.Load())
		if errors.As(err, &held) {
			return held
		}
		require.True(t, feishusynccontrol.IsRestrictedHoldReadConflict(err),
			"only a classified restricted-hold read conflict may re-read; got %v", err)
	}
	require.ErrorAs(t, err, &held)
	return held
}

// Installed before the fixture starts any Redis user. Arming is atomic so the
// live controller keeps running while only the final hold read is rejected.
type incidentHoldReadFault struct {
	armed atomic.Bool
	hits  atomic.Int32
}

type incidentHoldReadReply string

func (e incidentHoldReadReply) Error() string { return string(e) }
func (incidentHoldReadReply) RedisError()     {}

func (*incidentHoldReadFault) DialHook(next redis.DialHook) redis.DialHook { return next }

func (*incidentHoldReadFault) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func (h *incidentHoldReadFault) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		args := cmd.Args()
		if cmd.Name() == "eval" && len(args) > 1 {
			script, ok := args[1].(string)
			if ok && strings.Contains(script, "SYSTEM_RESTRICTED_HOLD_CHANGED") &&
				h.armed.CompareAndSwap(true, false) {
				h.hits.Add(1)
				return incidentHoldReadReply("ERR SYSTEM_RESTRICTED_HOLD_CHANGED")
			}
		}
		return next(ctx, cmd)
	}
}

func TestIncidentProcessSyncHoldReadConflictPreservesSQLAtExhaustedBudgets(t *testing.T) {
	f, _, _ := incidentHoldFixture(t)
	old := time.Now().UTC().Add(-25 * time.Hour)
	log := &types.SyncLog{
		ID: uuid.NewString(), DataSourceID: f.source.ID, TenantID: f.source.TenantID,
		Status: types.SyncLogStatusRunning, Trigger: "scheduled", StartedAt: old, UpdatedAt: old,
	}
	require.NoError(t, f.db.Create(log).Error)
	raw, err := json.Marshal(types.DataSourceSyncPayload{
		DataSourceID: f.source.ID, SyncLogID: log.ID, TenantID: f.source.TenantID, Trigger: log.Trigger,
	})
	require.NoError(t, err)
	task := asynq.NewTask(types.TypeDataSourceSync, raw)
	before := incidentSQLSnapshot(t, f, f.source.ID, log.ID)
	remote, tokens := f.remote.Load(), f.tokens.Load()
	for _, tc := range []struct {
		name     string
		metadata bool
		budget   int
	}{{"no_metadata", false, 0}, {"zero_budget", true, 0}, {"exhausted_5", true, 5}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.metadata {
				ctx = types.WithTaskRetryMetadata(ctx, tc.budget, tc.budget)
			}
			hits := f.holdReadFault.hits.Load()
			f.holdReadFault.armed.Store(true)
			err := f.svc.ProcessSync(ctx, task)
			require.Equal(t, hits+1, f.holdReadFault.hits.Load(), "must reach the final read boundary")
			require.True(t, feishusynccontrol.IsRestrictedHoldReadConflict(err), "%v", err)
			var wait *feishusynccontrol.AutomaticSourceWait
			require.False(t, errors.As(err, &wait), "an unconfirmed read must not forge a policy hold")
			require.Equal(t, before, incidentSQLSnapshot(t, f, f.source.ID, log.ID))
			require.Equal(t, remote, f.remote.Load())
			require.Equal(t, tokens, f.tokens.Load())
		})
	}
	_ = incidentProcessExpectHold(t, f, f.source.ID, log.ID, before, task)
}

func TestIncidentProcessSyncForeignDeliveryNeverWritesEvenAfter24Hours(t *testing.T) {
	for _, status := range []string{types.DataSourceStatusActive, types.DataSourceStatusPaused} {
		t.Run(status, func(t *testing.T) { incidentForeignDelivery(t, status) })
	}
}

func incidentForeignDelivery(t *testing.T, status string) {
	t.Helper()
	f, _, _ := incidentHoldFixture(t)
	source := *f.source
	source.ID, source.Status = uuid.NewString(), status
	require.NoError(t, f.db.Create(&source).Error)
	old := time.Now().Add(-25 * time.Hour).UTC()
	log := types.SyncLog{
		ID: uuid.NewString(), DataSourceID: source.ID, TenantID: source.TenantID,
		Status: types.SyncLogStatusRunning, Trigger: "scheduled", StartedAt: old, UpdatedAt: old,
	}
	require.NoError(t, f.db.Create(&log).Error)
	payload := types.DataSourceSyncPayload{
		DataSourceID: source.ID, TenantID: source.TenantID,
		SyncLogID: log.ID, Trigger: "scheduled",
	}
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	task := asynq.NewTask(types.TypeDataSourceSync, raw)
	before := incidentSQLSnapshot(t, f, source.ID, log.ID)
	calls, tokens := f.remote.Load(), f.tokens.Load()
	for range 2 {
		wait := incidentProcessExpectHold(t, f, source.ID, log.ID, before, task)
		require.GreaterOrEqual(t, wait.Delay, 5*time.Minute)
		require.Less(t, wait.Delay, 5*time.Minute+5*time.Second)
	}
	f.incidentProcess.Store(true)
	opt := asynq.RedisClientOpt{Network: "unix", Addr: f.incidentSocket}
	client := asynq.NewClient(opt)
	inspector := asynq.NewInspector(opt)
	t.Cleanup(func() { _ = client.Close(); _ = inspector.Close() })
	id := "controlled-hold-" + uuid.NewString()
	_, err = client.Enqueue(task, asynq.Queue("approved_sync"), asynq.TaskID(id), asynq.MaxRetry(5))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		info, readErr := inspector.GetTaskInfo("approved_sync", id)
		return readErr == nil && info.State == asynq.TaskStateRetry && info.Retried == 0 && info.MaxRetry == 5
	}, 8*time.Second, 30*time.Millisecond)
	require.Equal(t, before, incidentSQLSnapshot(t, f, source.ID, log.ID))
	count, err := ReconcileDataSourceSyncs(context.Background(), f.db,
		syncQueueProbe{live: map[string]bool{types.SyncTaskKey(source.TenantID, source.ID, log.ID): true}})
	require.NoError(t, err)
	require.Zero(t, count)
	require.Equal(t, before, incidentSQLSnapshot(t, f, source.ID, log.ID))
	require.Equal(t, calls, f.remote.Load())
	require.Equal(t, tokens, f.tokens.Load())
}

func TestIncidentProcessSyncTargetPauseAndHardTripAreNotPolicyWait(t *testing.T) {
	for _, fault := range []string{"target_paused", "hard_trip", "invalid_principal"} {
		t.Run(fault, func(t *testing.T) {
			f, _, prefix := incidentHoldFixture(t)
			log := types.SyncLog{
				ID: uuid.NewString(), DataSourceID: f.source.ID,
				TenantID: f.source.TenantID, Status: types.SyncLogStatusRunning,
				Trigger: "scheduled", StartedAt: time.Now().UTC(),
			}
			require.NoError(t, f.db.Create(&log).Error)
			ctx := context.Background()
			switch fault {
			case "target_paused":
				require.NoError(t, f.db.Model(&types.DataSource{}).Where("id=?", f.source.ID).
					Update("status", types.DataSourceStatusPaused).Error)
			case "hard_trip":
				require.NoError(t, f.incidentRedis.Set(ctx, prefix+"trip", "operator_emergency_stop", 0).Err())
			case "invalid_principal":
				ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: "invalid"})
			}
			raw, err := json.Marshal(types.DataSourceSyncPayload{
				DataSourceID: f.source.ID,
				TenantID:     f.source.TenantID, SyncLogID: log.ID, Trigger: log.Trigger,
			})
			require.NoError(t, err)
			err = f.svc.ProcessSync(ctx, asynq.NewTask(types.TypeDataSourceSync, raw))
			require.Error(t, err)
			var wait *feishusynccontrol.AutomaticSourceWait
			require.False(t, errors.As(err, &wait), "a real refusal must never become policy waiting")
		})
	}
}

func TestIncidentProcessSyncReservedRunPayloadTamperSkipsRetryWithoutClaim(t *testing.T) {
	f, web, _ := incidentHoldFixture(t)
	config, err := feishusafety.SourceConfigFingerprint(f.source.ID, f.source.KnowledgeBaseID,
		f.source.Type, f.source.LegacyAccessState, f.source.TenantID, f.source.Config)
	require.NoError(t, err)
	log := &types.SyncLog{
		DataSourceID: f.source.ID, TenantID: f.source.TenantID,
		Trigger: "manual", Status: types.SyncLogStatusRunning, StartedAt: time.Now().UTC(),
	}
	created, err := f.svc.syncLogRepo.CreateIfNoRunning(
		feishusynccontrol.BindAutomaticSyncLogAdmission(web, f.source.ID, config, false), log)
	require.NoError(t, err)
	require.True(t, created)
	incidentWaitReservedRun(t, f, log.ID)
	before := incidentSQLSnapshot(t, f, f.source.ID, log.ID)
	oldLog := &types.SyncLog{
		DataSourceID: f.source.ID, TenantID: f.source.TenantID,
		Trigger: "schedule", Status: types.SyncLogStatusRunning, StartedAt: time.Now().Add(-25 * time.Hour).UTC(),
	}
	require.NoError(t, f.db.Create(oldLog).Error) // Synthetic preexisting delivery, never another API reservation.
	oldBefore := incidentSQLSnapshot(t, f, f.source.ID, oldLog.ID)
	oldRaw, err := json.Marshal(types.DataSourceSyncPayload{
		DataSourceID: f.source.ID,
		TenantID:     f.source.TenantID, SyncLogID: oldLog.ID, Trigger: oldLog.Trigger,
	})
	require.NoError(t, err)
	_ = incidentProcessExpectHold(t, f, f.source.ID, oldLog.ID, oldBefore,
		asynq.NewTask(types.TypeDataSourceSync, oldRaw))
	for _, fault := range []string{"force_full", "trigger", "reconciliation", "max_items"} {
		payload := types.DataSourceSyncPayload{
			DataSourceID: f.source.ID,
			TenantID:     f.source.TenantID, SyncLogID: log.ID, Trigger: "manual",
		}
		switch fault {
		case "force_full":
			payload.ForceFull = true
		case "trigger":
			payload.Trigger = "scheduled"
		case "reconciliation":
			payload.ReconciliationPolicyID = uuid.NewString()
		case "max_items":
			payload.MaxItems = 1
		}
		raw, err := json.Marshal(payload)
		require.NoError(t, err)
		err = f.svc.ProcessSync(context.Background(), asynq.NewTask(types.TypeDataSourceSync, raw))
		require.ErrorIs(t, err, asynq.SkipRetry, fault)
		var wait *feishusynccontrol.AutomaticSourceWait
		require.False(t, errors.As(err, &wait), fault)
		require.Equal(t, before, incidentSQLSnapshot(t, f, f.source.ID, log.ID), fault)
	}
}

// Keep the two views separate without a new authorization path or DB handle.
// PrincipalFromContext's UserID fallback is a private-read identity, not an
// explicit PrincipalContextKey accepted from HTTP. The original worker remains
// unchanged, and both views retain the DB-issued Claim and installed live guard.
func incidentAssertWorkerReadView(
	work, read context.Context, t *testing.T, f *workerSourceIdentityFixture, owner types.SyncExecution,
) {
	t.Helper()
	for _, ctx := range []context.Context{work, read} {
		require.Nil(t, ctx.Value(types.PrincipalContextKey), "never inject an HTTP principal into publication")
		_, key := types.TenantAPIKeyScopeFromContext(ctx)
		require.False(t, key)
		execution, ok := types.SyncExecutionFromContext(ctx)
		require.True(t, ok)
		require.Equal(t, owner, execution)
		require.EqualValues(t, 1, execution.Generation)
	}
	require.Empty(t, types.PrivateKBReadUser(work), "read view must not mutate original worker")
	_, principal := types.PrincipalFromContext(work)
	require.False(t, principal)
	require.Equal(t, f.user.ID, types.PrivateKBReadUser(read))
	fallback, ok := types.PrincipalFromContext(read)
	require.True(t, ok, "existing UserID fallback supplies only the private read view")
	require.Equal(t, types.Principal{Type: types.PrincipalWebUser, ID: f.user.ID}, fallback)
	require.True(t, types.PrivateKBGuardsEnabled(f.db))
	persisted, err := types.PrivateKBOwner(f.db.WithContext(read), f.source.KnowledgeBaseID)
	require.NoError(t, err)
	require.Equal(t, f.user.ID, persisted)
	require.NoError(t, types.CheckPrivateKBRead(f.db.WithContext(read), "", f.source.KnowledgeBaseID))
	require.ErrorIs(t, types.CheckPrivateKBRead(f.db.WithContext(work), "", f.source.KnowledgeBaseID),
		types.ErrPrivateKnowledgeBase)
	other := uuid.NewString()
	wrong := types.WithCaller(work, types.Caller{TenantID: owner.TenantID, UserID: other})
	wrong = context.WithValue(wrong, types.UserIDContextKey, other)
	require.Equal(t, other, types.PrivateKBReadUser(wrong))
	require.ErrorIs(t, types.CheckPrivateKBRead(f.db.WithContext(wrong), "", f.source.KnowledgeBaseID),
		types.ErrPrivateKnowledgeBase, "fallback alone cannot replace persisted ownership")
}

// These are actual SQL/production guard checks, never a replacement guard.
func incidentAssertPublicationFences(
	ctx context.Context, t *testing.T, f *workerSourceIdentityFixture, owner types.SyncExecution,
) {
	t.Helper()
	var count int64
	require.NoError(t, f.db.Model(&types.SyncLog{}).Where(
		"id=? AND data_source_id=? AND tenant_id=? AND status=? AND execution_claimed=true AND execution_generation=?",
		owner.SyncLogID, owner.DataSourceID, owner.TenantID, types.SyncLogStatusRunning, owner.Generation,
	).Count(&count).Error)
	require.EqualValues(t, 1, count)
	for table, name := range map[string]string{
		"knowledges": "feishu_legacy_knowledge_fence",
		"chunks":     "feishu_legacy_chunk_fence",
		"embeddings": "feishu_legacy_embedding_fence",
	} {
		require.NoError(t, f.db.Raw(
			"SELECT count(*) FROM pg_trigger WHERE tgrelid=?::regclass AND tgname=? "+
				"AND NOT tgisinternal AND tgenabled IN ('O','A')", table, name,
		).Scan(&count).Error)
		require.EqualValues(t, 1, count, "publication fence must remain enabled: %s", name)
	}
	require.NoError(t, f.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return types.CheckReconciliationPublication(tx)
	}))
	http := types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: f.user.ID})
	require.ErrorIs(t, f.db.WithContext(http).Transaction(func(tx *gorm.DB) error {
		return types.CheckReconciliationPublication(tx)
	}), feishusynccontrol.ErrRecoveryRejected, "original live guard must reject explicit HTTP identity")
	stale := owner
	stale.Generation++
	require.ErrorIs(t, f.db.WithContext(types.WithSyncExecution(ctx, stale)).Transaction(func(tx *gorm.DB) error {
		return types.CheckReconciliationPublication(tx)
	}), types.ErrLegacySourceRestricted, "original guard proof must stay bound to actual Claim generation")
}

// Real end-to-end service fixture: real FeishuLegacyStore Begin->Prepare->Publish
// ->WriteExecution->background controller Step(advanceCanary)->real SQL witness
// and operator_canary_verified_hold->real DataSourceService.ProcessSync driven by
// native Asynq finite retry budget (MaxRetry(5) like production) on >24h foreign
// and target stale runs, plus hard-close refusal controls. Never writes synthetic
// witness rows or manual Redis hold.
func incidentRealPublishedVerifiedHold(t *testing.T) (*workerSourceIdentityFixture, context.Context, string) {
	t.Helper()
	f, web, prefix, modelID := incidentHoldFixtureWithModel(t, true)
	config, err := feishusafety.SourceConfigFingerprint(
		f.source.ID, f.source.KnowledgeBaseID, f.source.Type,
		f.source.LegacyAccessState, f.source.TenantID, f.source.Config,
	)
	require.NoError(t, err)
	log := &types.SyncLog{
		DataSourceID: f.source.ID, TenantID: f.source.TenantID,
		Trigger: "manual", Status: types.SyncLogStatusRunning, StartedAt: time.Now().UTC(),
	}
	created, err := f.svc.syncLogRepo.CreateIfNoRunning(
		feishusynccontrol.BindAutomaticSyncLogAdmission(web, f.source.ID, config, false), log,
	)
	require.NoError(t, err)
	require.True(t, created)
	incidentWaitReservedRun(t, f, log.ID)
	execRepo := f.svc.syncLogRepo.(interfaces.SyncExecutionRepository)
	work, handled, err := feishusynccontrol.PrepareAutomaticSourceExecution(
		context.Background(), f.source.ID, log.ID, f.source.TenantID,
	)
	require.NoError(t, err)
	require.True(t, handled)
	owner, claimed, err := execRepo.ClaimExecution(work, f.source.ID, log.ID, f.source.TenantID)
	require.NoError(t, err)
	require.True(t, claimed)
	require.EqualValues(t, 1, owner.Generation)
	work = types.WithLegacyReceiptSet(types.WithSyncExecution(work, owner))
	work = feishusafety.LegacyContext(work, f.source.Type, f.source.ID)
	work = feishusafety.WithRecoveryExecution(work, config, log.ID, owner.Generation)
	work, _, err = feishusynccontrol.BindApprovedSource(work, f.source.ID, config)
	require.NoError(t, err)
	require.NoError(t, feishusafety.Check(work))
	var kb types.KnowledgeBase
	require.NoError(t, f.db.WithContext(web).First(&kb, "id=?", f.source.KnowledgeBaseID).Error)
	body := []byte("Synthetic service canary publication; no enterprise document content.")
	original := filepath.Join(t.TempDir(), "synthetic-service-canary.md")
	require.NoError(t, os.WriteFile(original, body, 0o600))
	sum := sha256.Sum256(body)
	sourceHash := hex.EncodeToString(sum[:])
	store := repository.NewFeishuLegacyStore(f.db)
	// Reuse the real production owner credential/source guard wiring while
	// keeping the original worker pure and verifying live guard refusal.
	publishCtx, err := f.svc.bindFeishuSource(work, f.source)
	require.NoError(t, err)
	guard, hasGuard := types.FeishuSourceGuardFromContext(publishCtx)
	require.True(t, hasGuard, "real bindFeishuSource must install the source commit guard")
	rollback := errors.New("rollback isolated guard refusal check")
	require.ErrorIs(t, f.db.WithContext(publishCtx).Transaction(func(tx *gorm.DB) error {
		require.NoError(t, tx.Model(&types.User{}).Where("id=?", f.user.ID).
			Update("is_active", false).Error)
		require.Error(t, guard(tx), "real source commit guard must reject revoked owner")
		return rollback
	}), rollback)
	incidentAssertWorkerReadView(work, publishCtx, t, f, owner)
	incidentAssertPublicationFences(publishCtx, t, f, owner)
	// A second real Claim cannot turn this active manual gen1 into gen2.
	_, duplicate, err := execRepo.ClaimExecution(work, f.source.ID, log.ID, f.source.TenantID)
	require.NoError(t, err)
	require.False(t, duplicate)
	stamp, err := store.ModelStamp(publishCtx, modelID)
	require.NoError(t, err)
	item := &types.FetchedItem{
		ExternalID: "synthetic-service-item", UpdatedAt: time.Now().UTC(),
		Content: body, FileName: "synthetic-service-canary.md",
	}
	resource, attempt, err := store.Begin(publishCtx, f.source, item, sourceHash)
	require.NoError(t, err)
	metadata, err := json.Marshal(map[string]string{
		"datasource_id": f.source.ID, "external_id": item.ExternalID, "source_resource_id": "fixture-root",
	})
	require.NoError(t, err)
	chunk := &types.Chunk{
		ID: uuid.NewString(), TenantID: f.source.TenantID, KnowledgeBaseID: kb.ID,
		KnowledgeID: resource.KnowledgeID, Content: string(body), IsEnabled: true, IndexStatus: "ready",
		ChunkType: "text", RelationChunks: types.JSON(`[]`), IndirectRelationChunks: types.JSON(`[]`),
		Metadata: types.JSON(`{}`),
	}
	manifest := types.FeishuLegacyManifest{
		Knowledge: types.Knowledge{
			ID: resource.KnowledgeID, TenantID: f.source.TenantID,
			KnowledgeBaseID: kb.ID, Title: "Synthetic service canary", Type: "file", Channel: "feishu",
			FileName: item.FileName, FileType: "md", FilePath: original, FileHash: sourceHash,
			Metadata: types.JSON(metadata),
		},
		Chunks: []*types.Chunk{chunk}, EmbeddingModelID: modelID,
		KBConfigSHA256: repository.LegacyKBConfigHash(&kb), ModelStamp: stamp, Dimension: 3,
	}
	require.NoError(t, store.Prepare(publishCtx, f.source, attempt, manifest, [][]float32{{1, 0, 0}}))
	publication, err := store.Publish(publishCtx, f.source, attempt)
	require.NoError(t, err)
	require.EqualValues(t, 1, publication.Chunks)
	require.EqualValues(t, 1, publication.Vectors)
	incidentAssertWorkerReadView(work, publishCtx, t, f, owner)
	incidentAssertPublicationFences(publishCtx, t, f, owner)
	types.AddLegacyReceipt(work, *publication)
	finished := time.Now().UTC()
	log.Status, log.FinishedAt = types.SyncLogStatusSuccess, &finished
	written, err := execRepo.WriteExecution(work, owner, f.source, log, true)
	require.NoError(t, err)
	require.True(t, written)
	// Wait for the real background controller Step->advanceCanary to persist the
	// SQL witness, switch to blocked+operator_canary_verified_hold and DEL permit.
	require.Eventually(t, func() bool {
		return f.incidentRedis.Get(web, prefix+"trip").Val() == "operator_canary_verified_hold" &&
			f.incidentRedis.Exists(web, f.guard.PermitKey()).Val() == 0
	}, 8*time.Second, 50*time.Millisecond)
	rawState, err := f.incidentRedis.Get(web, prefix+"system_service").Result()
	require.NoError(t, err)
	var held struct {
		Epoch             string `json:"epoch"`
		Phase             string `json:"phase"`
		CanaryRunID       string `json:"canary_run_id"`
		CanaryProofSHA256 string `json:"canary_proof_sha256"`
	}
	require.NoError(t, json.Unmarshal([]byte(rawState), &held))
	require.Equal(t, "blocked", held.Phase)
	require.Equal(t, log.ID, held.CanaryRunID)
	require.Len(t, held.CanaryProofSHA256, 64)
	var witnessRow types.SystemSetting
	require.NoError(
		t,
		f.db.First(&witnessRow, "key=?", "integration.feishu.automatic_service_v1.canary."+held.Epoch+"."+log.ID).Error,
	)
	return f, web, prefix
}

func TestIncidentProcessSyncVerifiedHoldDelaysForeignAndRejectsHardClose(t *testing.T) {
	f, web, prefix := incidentRealPublishedVerifiedHold(t)
	foreign := *f.source
	foreign.ID = uuid.NewString()
	require.NoError(t, f.db.Create(&foreign).Error)
	old := time.Now().Add(-26 * time.Hour).UTC()
	foreignLog := types.SyncLog{
		ID: uuid.NewString(), DataSourceID: foreign.ID, TenantID: foreign.TenantID,
		Status: types.SyncLogStatusRunning, Trigger: "scheduled", StartedAt: old, UpdatedAt: old,
	}
	require.NoError(t, f.db.Create(&foreignLog).Error)
	oldTargetLog := types.SyncLog{
		ID: uuid.NewString(), DataSourceID: f.source.ID, TenantID: f.source.TenantID,
		Status: types.SyncLogStatusRunning, Trigger: "schedule", StartedAt: old, UpdatedAt: old,
	}
	require.NoError(t, f.db.Create(&oldTargetLog).Error)
	foreignBefore := incidentSQLSnapshot(t, f, foreign.ID, foreignLog.ID)
	targetBefore := incidentSQLSnapshot(t, f, f.source.ID, oldTargetLog.ID)
	callsBefore, tokensBefore := f.remote.Load(), f.tokens.Load()
	cases := []struct {
		name     string
		sourceID string
		logID    string
		trigger  string
		before   [2]string
	}{
		{"foreign_gt24h", foreign.ID, foreignLog.ID, "scheduled", foreignBefore},
		{"target_old_run_gt24h", f.source.ID, oldTargetLog.ID, "schedule", targetBefore},
	}
	f.incidentProcess.Store(true)
	opt := asynq.RedisClientOpt{Network: "unix", Addr: f.incidentSocket}
	client := asynq.NewClient(opt)
	inspector := asynq.NewInspector(opt)
	t.Cleanup(func() { _ = client.Close(); _ = inspector.Close() })
	for _, tc := range cases {
		rawPayload, err := json.Marshal(types.DataSourceSyncPayload{
			DataSourceID: tc.sourceID, TenantID: f.source.TenantID, SyncLogID: tc.logID, Trigger: tc.trigger,
		})
		require.NoError(t, err)
		task := asynq.NewTask(types.TypeDataSourceSync, rawPayload)
		err = f.svc.ProcessSync(context.Background(), task)
		var wait *feishusynccontrol.AutomaticSourceWait
		require.ErrorAs(t, err, &wait, tc.name)
		require.GreaterOrEqual(t, wait.Delay, 5*time.Minute, tc.name)
		require.Less(t, wait.Delay, 5*time.Minute+5*time.Second, tc.name)
		require.Equal(t, tc.before, incidentSQLSnapshot(t, f, tc.sourceID, tc.logID), tc.name)
		taskID := "real-verified-hold-" + uuid.NewString()
		_, err = client.Enqueue(task, asynq.Queue("approved_sync"), asynq.TaskID(taskID), asynq.MaxRetry(5))
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			info, readErr := inspector.GetTaskInfo("approved_sync", taskID)
			return readErr == nil && info.State == asynq.TaskStateRetry && info.Retried == 0 && info.MaxRetry == 5
		}, 8*time.Second, 30*time.Millisecond, tc.name)
		require.Equal(t, tc.before, incidentSQLSnapshot(t, f, tc.sourceID, tc.logID), tc.name)
	}
	require.Equal(t, callsBefore, f.remote.Load())
	require.Equal(t, tokensBefore, f.tokens.Load())
	for _, hardTrip := range []string{"operator_manual_canary_closed", "operator_emergency_stop"} {
		require.NoError(t, f.incidentRedis.Set(web, prefix+"trip", hardTrip, 0).Err())
		for _, tc := range cases {
			// The first hard refusal finalizes an unclaimed intent. Give each
			// independent stop its own row; a terminal duplicate is an idempotent
			// no-op and cannot prove admission under the next stop condition.
			refused := types.SyncLog{
				ID: uuid.NewString(), DataSourceID: tc.sourceID, TenantID: f.source.TenantID,
				Status: types.SyncLogStatusRunning, Trigger: tc.trigger, StartedAt: old, UpdatedAt: old,
			}
			require.NoError(t, f.db.Create(&refused).Error)
			rawPayload, err := json.Marshal(types.DataSourceSyncPayload{
				DataSourceID: tc.sourceID, TenantID: f.source.TenantID, SyncLogID: refused.ID, Trigger: tc.trigger,
			})
			require.NoError(t, err)
			task := asynq.NewTask(types.TypeDataSourceSync, rawPayload)
			err = f.svc.ProcessSync(context.Background(), task)
			require.ErrorIs(t, err, feishusynccontrol.ErrNormalQueueStopped, hardTrip+"/"+tc.name)
			var blockedWait *feishusynccontrol.AutomaticSourceWait
			require.False(t, errors.As(err, &blockedWait), hardTrip+"/"+tc.name)
			var terminal types.SyncLog
			require.NoError(t, f.db.First(&terminal, "id=?", refused.ID).Error)
			require.Equal(t, types.SyncLogStatusFailed, terminal.Status)
			require.False(t, terminal.ExecutionClaimed)
			require.NotNil(t, terminal.FinishedAt)
			closed := incidentSQLSnapshot(t, f, tc.sourceID, refused.ID)
			require.NoError(t, f.svc.ProcessSync(context.Background(), task), "terminal duplicate is a no-op")
			require.Equal(t, closed, incidentSQLSnapshot(t, f, tc.sourceID, refused.ID))
			require.Equal(t, callsBefore, f.remote.Load())
			require.Equal(t, tokensBefore, f.tokens.Load())
		}
	}
}

func TestIncidentProcessSyncClaimedForeignRefusedAndManualCanaryRemainsGenOne(t *testing.T) {
	f, web, _ := incidentHoldFixture(t)
	foreign := *f.source
	foreign.ID = uuid.NewString()
	require.NoError(t, f.db.Create(&foreign).Error)
	claimedForeign := types.SyncLog{
		ID: uuid.NewString(), DataSourceID: foreign.ID, TenantID: foreign.TenantID,
		Status: types.SyncLogStatusRunning, Trigger: "scheduled",
		ExecutionClaimed: true, ExecutionGeneration: 1,
		StartedAt: time.Now().Add(-2 * time.Hour).UTC(), UpdatedAt: time.Now().Add(-2 * time.Hour).UTC(),
	}
	require.NoError(t, f.db.Create(&claimedForeign).Error)
	foreignPayload, err := json.Marshal(types.DataSourceSyncPayload{
		DataSourceID: foreign.ID, TenantID: foreign.TenantID, SyncLogID: claimedForeign.ID, Trigger: "scheduled",
	})
	require.NoError(t, err)
	err = f.svc.ProcessSync(context.Background(), asynq.NewTask(types.TypeDataSourceSync, foreignPayload))
	require.ErrorIs(t, err, feishusynccontrol.ErrRecoveryRejected)
	var wait *feishusynccontrol.AutomaticSourceWait
	require.False(t, errors.As(err, &wait))
	config, err := feishusafety.SourceConfigFingerprint(f.source.ID, f.source.KnowledgeBaseID,
		f.source.Type, f.source.LegacyAccessState, f.source.TenantID, f.source.Config)
	require.NoError(t, err)
	reserved := &types.SyncLog{
		DataSourceID: f.source.ID, TenantID: f.source.TenantID,
		Trigger: "manual", Status: types.SyncLogStatusRunning, StartedAt: time.Now().UTC(),
	}
	created, err := f.svc.syncLogRepo.CreateIfNoRunning(
		feishusynccontrol.BindAutomaticSyncLogAdmission(web, f.source.ID, config, false), reserved,
	)
	require.NoError(t, err)
	require.True(t, created)
	incidentWaitReservedRun(t, f, reserved.ID)
	execRepo := f.svc.syncLogRepo.(interfaces.SyncExecutionRepository)
	work, handled, err := feishusynccontrol.PrepareAutomaticSourceExecution(
		context.Background(), f.source.ID, reserved.ID, f.source.TenantID,
	)
	require.NoError(t, err)
	require.True(t, handled)
	owner, claimed, err := execRepo.ClaimExecution(work, f.source.ID, reserved.ID, f.source.TenantID)
	require.NoError(t, err)
	require.True(t, claimed)
	require.EqualValues(t, 1, owner.Generation)
	stale := time.Now().Add(-2 * types.SyncExecutionStaleAfter).UTC()
	require.NoError(t, f.db.Model(&types.SyncLog{}).Where("id=?", reserved.ID).Update("updated_at", stale).Error)
	_, _, err = feishusynccontrol.PrepareAutomaticSourceExecution(
		context.Background(), f.source.ID, reserved.ID, f.source.TenantID,
	)
	require.ErrorIs(t, err, types.ErrStaleSyncExecution, "manual canary must never reclaim generation 2")
}
