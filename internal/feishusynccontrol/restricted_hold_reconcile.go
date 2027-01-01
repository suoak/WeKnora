package feishusynccontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/feishusafety"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// IsVerifiedRestrictedPolicyHoldTask is a classification filter, not admission
// authority. Only the exact error returned after the controller's final atomic
// check can suppress a business dead letter. Asynq still owns task transitions.
func IsVerifiedRestrictedPolicyHoldTask(ctx context.Context, task *asynq.Task, err error) bool {
	wait, ok := err.(*AutomaticSourceWait)
	if !ok || wait == nil || task == nil || task.Type() != types.TypeDataSourceSync {
		return false
	}
	held, ok := wait.Cause.(*restrictedSourceHold)
	if !ok || held == nil || !canonicalSystemSource(held.epoch) ||
		!canonicalSystemSource(held.source) || !canonicalSystemSource(held.run) {
		return false
	}
	id, hasID := asynq.GetTaskID(ctx)
	queue, hasQueue := asynq.GetQueueName(ctx)
	if !hasID || id == "" || !hasQueue || (queue != types.QueueSync && queue != types.QueueApprovedSync) {
		return false
	}
	var payload types.DataSourceSyncPayload
	return json.Unmarshal(task.Payload(), &payload) == nil && payload.TenantID > 0 &&
		payload.DataSourceID == held.source && payload.SyncLogID == held.run
}

// restrictedSourceAdmission is shared by delivery admission and reconciliation.
// It only reads SQL/Redis and never binds a source, claims a run or issues a
// permit. The caller must first verify current(), including its signed receipt.
func (s *automaticService) restrictedSourceAdmission(
	ctx context.Context, tx *gorm.DB, state systemServiceState, raw string,
	ds *types.DataSource, log *types.SyncLog, config string,
) (bool, error) {
	if !restrictedSystemSource(state) {
		return false, nil
	}
	work := s.db
	if tx != nil {
		work = tx
	}
	source, run, tenant := ds.ID, log.ID, ds.TenantID
	trip, err := systemRead(ctx, s.c.Client, s.c.prefix+"trip")
	if err != nil {
		return false, err
	}
	verifiedHold := state.ManualCanaryLocked && state.Phase == "blocked" &&
		state.CanaryProofSHA256 != "" && trip == incidentVerifiedHoldMarker
	expected := scopedServiceMarker
	if verifiedHold {
		expected = incidentVerifiedHoldMarker
	} else if state.ManualCanaryLocked {
		expected = incidentCanaryMarker
	}
	if trip != expected {
		return false, ErrNormalQueueStopped
	}
	allowed := false
	for _, id := range state.AllowedSourceIDs {
		allowed = allowed || id == source
	}
	if !allowed {
		if log.ExecutionClaimed {
			return false, ErrRecoveryRejected
		}
		return false, s.holdRestrictedDelivery(ctx, state, raw, source, run)
	}
	if ds.Status == types.DataSourceStatusPaused {
		return false, ErrRecoveryRejected
	}
	if err := s.checkIncidentSourceConfig(ctx, tx, state, source, config); err != nil {
		return false, err
	}
	if _, err := automaticBackgroundSourceAuthority(ctx, work, nil, source, config); err != nil {
		return false, err
	}
	if state.ManualCanaryLocked {
		reservation, err := readManualCanaryRun(ctx, work, state)
		if err != nil {
			return false, err
		}
		if reservation == nil || reservation.RunID != run {
			if log.ExecutionClaimed {
				return false, ErrRecoveryRejected
			}
			return false, s.holdRestrictedDelivery(ctx, state, raw, source, run)
		}
		if verifiedHold {
			return false, ErrNormalQueueStopped
		}
		if log.ExecutionClaimed || log.ExecutionGeneration > 0 {
			return false, types.ErrStaleSyncExecution
		}
		if log.Trigger != "manual" {
			return false, &invalidAutomaticTaskShape{code: "reserved_trigger_changed"}
		}
	}
	trip, err = systemRead(ctx, s.c.Client, s.c.prefix+"trip")
	if err != nil {
		return false, err
	}
	if err := systemSourceQueuePolicy(state, trip, source, false); err != nil {
		return false, err
	}
	if state.ManualCanaryLocked {
		if log.Trigger != "manual" {
			return false, ErrRecoveryRejected
		}
		if err := requireManualCanaryRun(ctx, work, state, source, run, config, tenant); err != nil {
			return false, err
		}
		return false, nil
	}
	return !verifiedHold && trip == scopedServiceMarker, nil
}

// CheckRestrictedReconcileHold runs inside the source-locked orphan transaction.
// Positive proof preserves SQL. Unknown state aborts the transaction; a known
// ordinary refusal retains the existing orphan policy. Generation > 0 is valid
// for an already released run that exhausted its native queue retry budget.
func CheckRestrictedReconcileHold(
	ctx context.Context, tx *gorm.DB, ds *types.DataSource, snapshot *types.SyncLog,
) (bool, error) {
	m := Recovery()
	if m == nil || m.system == nil || ds == nil || snapshot == nil ||
		!types.FeishuConnectorType(ds.Type) || snapshot.Status != types.SyncLogStatusRunning ||
		snapshot.ExecutionClaimed {
		return false, nil
	}
	if tx == nil || ds.ID != snapshot.DataSourceID || ds.TenantID != snapshot.TenantID {
		return false, ErrRecoveryRejected
	}
	if m.system.c.Guard.LocalClosed() {
		return false, nil
	}
	ctx = context.WithValue(ctx, systemServiceTransactionKey{}, tx.Clauses(clause.Locking{Strength: "SHARE"}))
	state, raw, err := m.system.current(ctx)
	if errors.Is(err, redis.Nil) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !restrictedSystemSource(state) {
		return false, nil
	}
	var current types.SyncLog
	if err := tx.WithContext(ctx).First(&current, "id=? AND data_source_id=? AND tenant_id=?",
		snapshot.ID, ds.ID, ds.TenantID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, err
	}
	if current.Status != types.SyncLogStatusRunning || current.ExecutionClaimed ||
		current.ExecutionGeneration != snapshot.ExecutionGeneration {
		return false, nil
	}
	config, err := feishusafety.SourceConfigFingerprint(
		ds.ID, ds.KnowledgeBaseID, ds.Type, ds.LegacyAccessState, ds.TenantID, ds.Config)
	if err != nil {
		return false, err
	}
	_, err = m.system.restrictedSourceAdmission(ctx, tx, state, raw, ds, &current, config)
	if held, ok := err.(*restrictedSourceHold); ok && held != nil {
		return canonicalSystemSource(held.epoch) && held.source == ds.ID && held.run == current.ID, nil
	}
	if errors.Is(err, ErrRecoveryRejected) || errors.Is(err, ErrNormalQueueStopped) ||
		errors.Is(err, types.ErrStaleSyncExecution) ||
		errors.Is(err, feishusafety.ErrSourceAdmissionChanged) || RejectedAutomaticTaskShape(err) {
		return false, nil
	}
	return false, err
}

var (
	// ErrArchivedHeldTaskMissing reports that the original archived task is unavailable.
	ErrArchivedHeldTaskMissing = errors.New("archived_held_task_missing")
	// ErrArchivedHeldTaskLookupRequired reports an ambiguous recovery needing inspection.
	ErrArchivedHeldTaskLookupRequired = errors.New("archived_held_task_lookup_required")
)

// ArchivedHeldTask identifies an existing task; it contains no replacement
// payload or retry options. Recovery is explicit and never scans other sources.
type ArchivedHeldTask struct {
	Queue        string    `json:"queue"`
	TaskID       string    `json:"task_id"`
	SourceID     string    `json:"source_id"`
	RunID        string    `json:"run_id"`
	TenantID     uint64    `json:"tenant_id"`
	LastFailedAt time.Time `json:"last_failed_at"`
}

// RecoverArchivedHeldTask requests one native RunTask, without recreating the
// task or resetting its retry budget. Only the currently approved target in
// scoped_normal is eligible. A nil error means queued, not business success.
// An ambiguous RunTask response is never retried: the operator must inspect
// TaskInfo and the original SQL run before deciding on any further action.
func (m *RecoveryManager) RecoverArchivedHeldTask(ctx context.Context, actor string, request ArchivedHeldTask) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if request.TaskID == "" || len(request.TaskID) > 256 ||
		(request.Queue != types.QueueSync && request.Queue != types.QueueApprovedSync) ||
		!canonicalSystemSource(request.SourceID) || !canonicalSystemSource(request.RunID) || request.TenantID == 0 ||
		request.LastFailedAt.IsZero() {
		return ErrRecoveryRejected
	}
	if _, err := m.incidentWebOperator(ctx, request.SourceID, actor); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Inspector uses Background internally. Use a private bounded client so a
	// row lock cannot wait behind application-wide pools or network retries.
	client, err := newArchivedHeldInspectorClient(m.system.c.Client)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	return m.recoverArchivedHeldTask(ctx, actor, request, asynq.NewInspectorFromRedisClient(client))
}

func newArchivedHeldInspectorClient(base redis.UniversalClient) (*redis.Client, error) {
	var shared *redis.Client
	switch client := base.(type) {
	case *redis.Client:
		shared = client
	case *ControlClient:
		if client != nil {
			shared = client.Client
		}
	}
	if shared == nil {
		return nil, ErrRecoveryRejected
	}
	options := *shared.Options()
	options.DialTimeout, options.ReadTimeout, options.WriteTimeout = 3*time.Second, 3*time.Second, 3*time.Second
	options.PoolTimeout, options.PoolSize, options.MinIdleConns = 3*time.Second, 1, 0
	options.MaxActiveConns, options.MaxIdleConns, options.MaxRetries = 1, 1, -1
	options.ContextTimeoutEnabled = true
	options.Dialer = redis.NewDialer(&options)
	return redis.NewClient(&options), nil
}

type archivedHeldTaskInspector interface {
	GetTaskInfo(string, string) (*asynq.TaskInfo, error)
	RunTask(string, string) error
}

// Private seam permits deterministic lost-response tests, not caller-supplied
// queue authority. The public method always builds a real bounded Inspector.
func (m *RecoveryManager) recoverArchivedHeldTask(
	ctx context.Context, actor string, request ArchivedHeldTask, inspector archivedHeldTaskInspector,
) error {
	info, err := inspector.GetTaskInfo(request.Queue, request.TaskID)
	if errors.Is(err, asynq.ErrTaskNotFound) || errors.Is(err, asynq.ErrQueueNotFound) {
		return ErrArchivedHeldTaskMissing
	}
	if err != nil {
		return err
	}
	if info == nil {
		return ErrArchivedHeldTaskLookupRequired
	}
	var payload types.DataSourceSyncPayload
	if info.ID != request.TaskID || info.Queue != request.Queue || info.Type != types.TypeDataSourceSync ||
		info.State != asynq.TaskStateArchived || info.MaxRetry < 0 || info.Retried < info.MaxRetry ||
		!info.LastFailedAt.Equal(request.LastFailedAt) ||
		info.LastErr != (&AutomaticSourceWait{Cause: &restrictedSourceHold{}}).Error() ||
		json.Unmarshal(info.Payload, &payload) != nil || payload.DataSourceID != request.SourceID ||
		payload.SyncLogID != request.RunID || payload.TenantID != request.TenantID ||
		payload.ForceFull || payload.MaxItems != 0 || payload.ReconciliationPolicyID != "" {
		return ErrRecoveryRejected
	}
	// Source-first locking matches ClaimExecution and the controller's receipt
	// preparation. The queue operation itself grants no execution authority;
	// a subsequent worker must obtain the normal SQL Claim and live fences.
	issued := false
	err = m.system.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var ds types.DataSource
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			First(&ds, "id=? AND tenant_id=?", request.SourceID, request.TenantID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrRecoveryRejected
			}
			return err
		}
		var log types.SyncLog
		if err := tx.First(&log, "id=? AND data_source_id=? AND tenant_id=?",
			request.RunID, ds.ID, ds.TenantID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrRecoveryRejected
			}
			return err
		}
		if ds.Status == types.DataSourceStatusPaused || !types.FeishuConnectorType(ds.Type) ||
			log.Status != types.SyncLogStatusRunning || log.ExecutionClaimed || log.Trigger != payload.Trigger {
			return ErrRecoveryRejected
		}
		work := automaticAuthorizationContext(ctx)
		work = context.WithValue(work, systemServiceTransactionKey{}, tx.Clauses(clause.Locking{Strength: "SHARE"}))
		state, raw, err := m.system.current(work)
		if err != nil {
			return err
		}
		if state.Phase != "scoped_normal" || state.ManualCanaryLocked || len(state.AllowedSourceIDs) != 1 ||
			state.AllowedSourceIDs[0] != ds.ID || m.system.c.Guard.LocalClosed() {
			return ErrRecoveryRejected
		}
		config, err := feishusafety.SourceConfigFingerprint(
			ds.ID, ds.KnowledgeBaseID, ds.Type, ds.LegacyAccessState, ds.TenantID, ds.Config)
		if err != nil {
			return err
		}
		if _, err := m.system.restrictedSourceAdmission(work, tx, state, raw, &ds, &log, config); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		latest, err := inspector.GetTaskInfo(request.Queue, request.TaskID)
		if err != nil || latest == nil || latest.State != asynq.TaskStateArchived || latest.ID != info.ID ||
			latest.Queue != info.Queue || latest.Type != info.Type || !bytes.Equal(latest.Payload, info.Payload) ||
			latest.Retried != info.Retried || latest.MaxRetry != info.MaxRetry || latest.LastErr != info.LastErr ||
			!latest.LastFailedAt.Equal(info.LastFailedAt) {
			return ErrArchivedHeldTaskLookupRequired
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := m.auditArchivedHeldTask(ctx, actor, request, state.Epoch, "requested"); err != nil {
			return err
		}
		issued = true
		if err := inspector.RunTask(request.Queue, request.TaskID); err != nil {
			_ = m.auditArchivedHeldTask(ctx, actor, request, state.Epoch, "lookup_required")
			return ErrArchivedHeldTaskLookupRequired
		}
		return m.auditArchivedHeldTask(ctx, actor, request, state.Epoch, "queued")
	})
	if issued && err != nil {
		return errors.Join(ErrArchivedHeldTaskLookupRequired, err)
	}
	return err
}

func (m *RecoveryManager) auditArchivedHeldTask(
	ctx context.Context, actor string, task ArchivedHeldTask, epoch, outcome string,
) error {
	raw, err := json.Marshal(map[string]any{
		"actor": actor, "source": task.SourceID, "run": task.RunID,
		"tenant": task.TenantID, "epoch": epoch, "task_sha256": digestBytes(task.Queue + ":" + task.TaskID),
		"outcome": outcome,
	})
	if err != nil {
		return err
	}
	if err := m.system.c.Audit(Event{Kind: "archived_held_task_recovery", Reason: string(raw), ctx: ctx}); err != nil {
		return err
	}
	return ctx.Err()
}
