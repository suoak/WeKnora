package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	// WikiMaxConflictRetries bounds durable snapshot/page-conflict retries
	// separately from the business generation fail_count budget.
	WikiMaxConflictRetries = 5

	// WikiConflictRetryScope isolates conflict-retry state rows inside task_pending_ops.
	WikiConflictRetryScope = "wiki_conflict_retry"
	// WikiConflictRetryTaskType identifies conflict-retry sidecar state rows.
	WikiConflictRetryTaskType = "wiki:conflict_retry"
	// WikiConflictExhaustedCode is the explicit dead-letter/span classification when conflict retries expire.
	WikiConflictExhaustedCode = "INPUT_SNAPSHOT_CONFLICT_EXHAUSTED"

	wikiConflictBackoffBase = 15 * time.Second
	wikiConflictBackoffMax  = 60 * time.Second
)

// WikiConflictRetryState tracks durable, claim-fenced conflict retry progress
// for one task_pending_ops ingest/retract operation without mutating fail_count or payload.
type WikiConflictRetryState struct {
	Version        int64      `json:"version"`
	OpID           int64      `json:"op_id"`
	KnowledgeID    string     `json:"knowledge_id"`
	ConflictCount  int        `json:"conflict_count"`
	LastErrorClass string     `json:"last_error_class"`
	SourceRevision string     `json:"source_revision,omitempty"`
	LastClaimAt    *time.Time `json:"last_claim_at,omitempty"`
	NextEligibleAt time.Time  `json:"next_eligible_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

// WikiConflictBackoff returns the bounded 15s / 30s / 60s retry delay for conflictCount >= 1.
func WikiConflictBackoff(conflictCount int) time.Duration {
	if conflictCount <= 1 {
		return wikiConflictBackoffBase
	}
	shift := conflictCount - 1
	if shift > 2 {
		shift = 2
	}
	delay := wikiConflictBackoffBase << shift
	if delay > wikiConflictBackoffMax {
		return wikiConflictBackoffMax
	}
	return delay
}

func wikiConflictDedupKey(opID int64) string {
	return fmt.Sprintf("op:%d", opID)
}

// IsWikiConflictExhausted reports whether the sidecar conflict count has already
// exceeded WikiMaxConflictRetries and must enter settlement-only archival.
func IsWikiConflictExhausted(state *WikiConflictRetryState) bool {
	return state != nil && state.ConflictCount > WikiMaxConflictRetries
}

// IsTaskPendingOpsDBRepo reports whether repo is the database-backed pending-op repository
// sharing storage with WikiPageRepository for atomic CAS settlement.
func IsTaskPendingOpsDBRepo(repo interfaces.TaskPendingOpsRepository) bool {
	_, ok := repo.(*taskPendingOpsRepository)
	return ok
}

// CheckWikiConflictRetryEligibility reports whether opID is eligible for a new retry
// attempt. Exhausted ops (ConflictCount > WikiMaxConflictRetries) are never eligible
// for renewed model execution even after backoff expires, and must go straight to
// settlement-only archival.
func CheckWikiConflictRetryEligibility(
	ctx context.Context,
	repo interfaces.WikiPageRepository,
	tenantID uint64,
	kbID string,
	opID int64,
	now time.Time,
) (eligible bool, nextEligibleAt time.Time, state *WikiConflictRetryState, err error) {
	if opID <= 0 || kbID == "" {
		return true, time.Time{}, nil, nil
	}
	r, ok := repo.(*wikiPageRepository)
	if !ok || r == nil || r.db == nil {
		return true, time.Time{}, nil, nil
	}
	var row types.TaskPendingOp
	q := privateWikiCheckpointDB(r.db.WithContext(ctx)).
		Where("task_type=? AND scope=? AND scope_id=? AND op='retry' AND dedup_key=?",
			WikiConflictRetryTaskType, WikiConflictRetryScope, kbID, wikiConflictDedupKey(opID))
	if tenantID > 0 {
		q = q.Where("tenant_id=?", tenantID)
	}
	err = q.Order("id DESC").Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return true, time.Time{}, nil, nil
	}
	if err != nil {
		return false, time.Time{}, nil, err
	}
	var parsed WikiConflictRetryState
	if err := json.Unmarshal(row.Payload, &parsed); err != nil {
		return false, time.Time{}, nil, err
	}
	if parsed.Version <= 0 {
		parsed.Version = int64(row.FailCount)
	}
	if parsed.ConflictCount > WikiMaxConflictRetries {
		return false, parsed.NextEligibleAt, &parsed, nil
	}
	if parsed.NextEligibleAt.After(now) {
		return false, parsed.NextEligibleAt, &parsed, nil
	}
	return true, parsed.NextEligibleAt, &parsed, nil
}

// RecordWikiConflictRetry atomically increments the conflict retry state for opID
// under claim-ownership CAS without modifying the ingest row's fail_count or payload.
// Repeated calls under the same claim timestamp are idempotent so a worker cannot double-count.
func RecordWikiConflictRetry(
	ctx context.Context,
	repo interfaces.WikiPageRepository,
	tenantID uint64,
	kbID string,
	opID int64,
	knowledgeID, errorClass, sourceRevision string,
	now time.Time,
) (*WikiConflictRetryState, bool, error) {
	if opID <= 0 || kbID == "" || tenantID == 0 {
		return nil, false, ErrWikiCheckpointConflict
	}
	r, ok := repo.(*wikiPageRepository)
	if !ok || r == nil || r.db == nil {
		return nil, false, ErrWikiCheckpointUnavailable
	}
	var (
		resultState WikiConflictRetryState
		exhausted   bool
	)
	err := privateWikiCheckpointDB(r.db.WithContext(ctx)).Transaction(func(tx *gorm.DB) error {
		if tx.Name() == "postgres" {
			lockKey := fmt.Sprintf("wiki-conflict-retry:%d:%s:%d", tenantID, kbID, opID)
			if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,0))", lockKey).Error; err != nil {
				return err
			}
		}
		var opRow types.TaskPendingOp
		opQuery := tx.Model(&types.TaskPendingOp{}).Select("id,tenant_id,scope_id,claimed_at")
		if tx.Name() == "postgres" {
			opQuery = opQuery.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		owner, hasOwner := types.WikiClaimOwnerFromContext(ctx)
		var claimStamp time.Time
		if hasOwner {
			if owner.TenantID != tenantID || owner.KBID != kbID {
				return types.ErrWikiClaimChanged
			}
			stamp, ok := owner.Claims[opID]
			if !ok || stamp.IsZero() {
				return types.ErrWikiClaimChanged
			}
			claimStamp = stamp
			opQuery = opQuery.Where(
				"id=? AND tenant_id=? AND scope=? AND scope_id=? AND task_type=? AND claimed_at=?",
				opID, tenantID, types.TaskScopeKnowledgeBase, kbID, types.TypeWikiIngest, claimStamp,
			)
		} else {
			opQuery = opQuery.Where(
				"id=? AND tenant_id=? AND scope=? AND scope_id=? AND task_type=?",
				opID, tenantID, types.TaskScopeKnowledgeBase, kbID, types.TypeWikiIngest,
			)
		}
		if err := opQuery.Take(&opRow).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return types.ErrWikiClaimChanged
			}
			return err
		}

		dedupKey := wikiConflictDedupKey(opID)
		var sidecar types.TaskPendingOp
		sidecarQuery := tx.Model(&types.TaskPendingOp{}).
			Where("tenant_id=? AND task_type=? AND scope=? AND scope_id=? AND op='retry' AND dedup_key=?",
				tenantID, WikiConflictRetryTaskType, WikiConflictRetryScope, kbID, dedupKey)
		if tx.Name() == "postgres" {
			sidecarQuery = sidecarQuery.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		err := sidecarQuery.Take(&sidecar).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			initialPayload, _ := json.Marshal(WikiConflictRetryState{
				Version:     0,
				OpID:        opID,
				KnowledgeID: knowledgeID,
			})
			sidecar = types.TaskPendingOp{
				TenantID:   tenantID,
				TaskType:   WikiConflictRetryTaskType,
				Scope:      WikiConflictRetryScope,
				ScopeID:    kbID,
				Op:         "retry",
				DedupKey:   dedupKey,
				Payload:    initialPayload,
				FailCount:  0,
				EnqueuedAt: now.UTC(),
			}
			if createErr := tx.Create(&sidecar).Error; createErr != nil {
				return createErr
			}
		} else if err != nil {
			return err
		}

		var state WikiConflictRetryState
		if len(sidecar.Payload) > 0 {
			if unmarshalErr := json.Unmarshal(sidecar.Payload, &state); unmarshalErr != nil {
				return unmarshalErr
			}
		}
		// Guard against duplicate recording under the exact same claim timestamp.
		if !claimStamp.IsZero() && state.LastClaimAt != nil && state.LastClaimAt.Equal(claimStamp) &&
			state.ConflictCount > 0 {
			if state.Version <= 0 {
				state.Version = int64(sidecar.FailCount)
			}
			resultState = state
			exhausted = state.ConflictCount > WikiMaxConflictRetries
			return nil
		}

		expectedVersion := sidecar.FailCount
		state.Version = int64(expectedVersion) + 1
		state.OpID = opID
		if knowledgeID != "" {
			state.KnowledgeID = knowledgeID
		}
		// Once exhausted (ConflictCount > WikiMaxConflictRetries), preserve the
		// recorded exhausted conflict count across re-delivery settlement retries
		// without inflating the count further.
		if state.ConflictCount <= WikiMaxConflictRetries {
			state.ConflictCount++
			if errorClass != "" {
				state.LastErrorClass = errorClass
			}
			if sourceRevision != "" {
				state.SourceRevision = sourceRevision
			}
			state.NextEligibleAt = now.UTC().Add(WikiConflictBackoff(state.ConflictCount))
		}
		state.UpdatedAt = now.UTC()
		if !claimStamp.IsZero() {
			stampCopy := claimStamp
			state.LastClaimAt = &stampCopy
		}
		encoded, marshalErr := json.Marshal(state)
		if marshalErr != nil {
			return marshalErr
		}
		res := tx.Model(&types.TaskPendingOp{}).
			Where("id=? AND tenant_id=? AND fail_count=?", sidecar.ID, tenantID, expectedVersion).
			Updates(map[string]any{
				"fail_count": int(state.Version),
				"payload":    encoded,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return types.ErrWikiClaimChanged
		}
		resultState = state
		exhausted = state.ConflictCount > WikiMaxConflictRetries
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return &resultState, exhausted, nil
}

// SettleExhaustedWikiConflict atomically verifies claim ownership and sidecar version CAS,
// archives the dead-letter entry, removes the exact pending row and sidecar row, and releases
// the knowledge's finalizing slot inside a single transaction. A stale owner returns
// types.ErrWikiClaimChanged without modifying dead letters, pending rows, sidecars, or slots.
func SettleExhaustedWikiConflict(
	ctx context.Context,
	repo interfaces.WikiPageRepository,
	dlRepo interfaces.TaskDeadLetterRepository,
	tenantID uint64,
	kbID string,
	opID int64,
	expectedVersion int64,
	dl *types.TaskDeadLetter,
	finalizeKnowledgeID string,
	expectedAttempt int,
) error {
	if opID <= 0 || kbID == "" || tenantID == 0 {
		return ErrWikiCheckpointConflict
	}
	if dlRepo == nil || dl == nil {
		return errors.New("terminal Wiki conflict failure requires durable dead letter")
	}
	// An Insert on an arbitrary wrapper cannot participate in this transaction.
	// Reject it before any write rather than leave a dead letter on rollback.
	if _, native := dlRepo.(*taskDeadLetterRepository); !native {
		return ErrWikiCheckpointUnavailable
	}
	r, ok := repo.(*wikiPageRepository)
	if !ok || r == nil || r.db == nil {
		return ErrWikiCheckpointUnavailable
	}
	return privateWikiCheckpointDB(r.db.WithContext(ctx)).Transaction(func(tx *gorm.DB) error {
		if tx.Name() == "postgres" {
			lockKey := fmt.Sprintf("wiki-conflict-retry:%d:%s:%d", tenantID, kbID, opID)
			if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,0))", lockKey).Error; err != nil {
				return err
			}
		}

		var opRow types.TaskPendingOp
		opQuery := tx.Model(&types.TaskPendingOp{}).Select("id,tenant_id,scope_id,claimed_at")
		if tx.Name() == "postgres" {
			opQuery = opQuery.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		owner, hasOwner := types.WikiClaimOwnerFromContext(ctx)
		var claimStamp time.Time
		if hasOwner {
			if owner.TenantID != tenantID || owner.KBID != kbID {
				return types.ErrWikiClaimChanged
			}
			stamp, ok := owner.Claims[opID]
			if !ok || stamp.IsZero() {
				return types.ErrWikiClaimChanged
			}
			claimStamp = stamp
			opQuery = opQuery.Where(
				"id=? AND tenant_id=? AND scope=? AND scope_id=? AND task_type=? AND claimed_at=?",
				opID, tenantID, types.TaskScopeKnowledgeBase, kbID, types.TypeWikiIngest, claimStamp,
			)
		} else {
			opQuery = opQuery.Where(
				"id=? AND tenant_id=? AND scope=? AND scope_id=? AND task_type=?",
				opID, tenantID, types.TaskScopeKnowledgeBase, kbID, types.TypeWikiIngest,
			)
		}
		if err := opQuery.Take(&opRow).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return types.ErrWikiClaimChanged
			}
			return err
		}

		var sidecar types.TaskPendingOp
		sidecarQuery := tx.Model(&types.TaskPendingOp{}).
			Where("tenant_id=? AND task_type=? AND scope=? AND scope_id=? AND op='retry' AND dedup_key=?",
				tenantID, WikiConflictRetryTaskType, WikiConflictRetryScope, kbID, wikiConflictDedupKey(opID))
		if tx.Name() == "postgres" {
			sidecarQuery = sidecarQuery.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := sidecarQuery.Take(&sidecar).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return types.ErrWikiClaimChanged
			}
			return err
		}
		if expectedVersion > 0 && int64(sidecar.FailCount) != expectedVersion {
			return types.ErrWikiClaimChanged
		}
		var state WikiConflictRetryState
		if err := json.Unmarshal(sidecar.Payload, &state); err != nil {
			return err
		}
		if state.ConflictCount <= WikiMaxConflictRetries {
			return ErrWikiCheckpointConflict
		}

		// Persist the dead letter on the settlement transaction's connection.
		if dl.TaskType == "" {
			return errors.New("task dead letters: task_type is required")
		}
		if dl.Scope == "" {
			dl.Scope = types.TaskScopeUnknown
		}
		if len(dl.Payload) == 0 {
			dl.Payload = []byte("{}")
		}
		if err := tx.Create(dl).Error; err != nil {
			return err
		}

		delOp := tx.Where(
			"id=? AND tenant_id=? AND scope=? AND scope_id=? AND task_type=? AND scope <> ?",
			opID, tenantID, types.TaskScopeKnowledgeBase, kbID, types.TypeWikiIngest, types.PersonalExactReceiptScope,
		)
		if hasOwner {
			delOp = delOp.Where("claimed_at=?", claimStamp)
		}
		opRes := delOp.Delete(&types.TaskPendingOp{})
		if opRes.Error != nil {
			return opRes.Error
		}
		if opRes.RowsAffected != 1 {
			return types.ErrWikiClaimChanged
		}

		sidecarRes := tx.Where("id=? AND tenant_id=? AND fail_count=?",
			sidecar.ID, tenantID, sidecar.FailCount).
			Delete(&types.TaskPendingOp{})
		if sidecarRes.Error != nil {
			return sidecarRes.Error
		}
		if sidecarRes.RowsAffected != 1 {
			return types.ErrWikiClaimChanged
		}

		if finalizeKnowledgeID != "" {
			if err := finalizeWikiSubtask(tx, tenantID, kbID, finalizeKnowledgeID, expectedAttempt); err != nil {
				return err
			}
		}
		return nil
	})
}

// SettleConsumedWikiPendingOps atomically removes consumed pending operations under claim
// ownership CAS, clears only their exact per-op sidecar rows, and finalizes the
// knowledge subtask slots in the same transaction. If any claimed row was reclaimed or
// missing (RowsAffected != 1), the entire transaction rolls back and returns ErrWikiClaimChanged.
func SettleConsumedWikiPendingOps(
	ctx context.Context,
	repo interfaces.WikiPageRepository,
	tenantID uint64,
	kbID string,
	opIDs []int64,
	finalizeAttempts map[string]int,
) error {
	if len(opIDs) == 0 && len(finalizeAttempts) == 0 {
		return nil
	}
	if kbID == "" || tenantID == 0 {
		return types.ErrWikiClaimChanged
	}
	r, ok := repo.(*wikiPageRepository)
	if !ok || r == nil || r.db == nil {
		return ErrWikiCheckpointUnavailable
	}
	uniqueOps := make([]int64, 0, len(opIDs))
	seenOps := make(map[int64]struct{}, len(opIDs))
	for _, id := range opIDs {
		if id <= 0 {
			continue
		}
		if _, dup := seenOps[id]; dup {
			continue
		}
		seenOps[id] = struct{}{}
		uniqueOps = append(uniqueOps, id)
	}
	sort.Slice(uniqueOps, func(i, j int) bool { return uniqueOps[i] < uniqueOps[j] })

	uniqueKIDs := make([]string, 0, len(finalizeAttempts))
	for kid := range finalizeAttempts {
		if kid == "" {
			continue
		}
		uniqueKIDs = append(uniqueKIDs, kid)
	}
	sort.Strings(uniqueKIDs)

	return privateWikiCheckpointDB(r.db.WithContext(ctx)).Transaction(func(tx *gorm.DB) error {
		owner, hasOwner := types.WikiClaimOwnerFromContext(ctx)
		if hasOwner && (owner.TenantID != tenantID || owner.KBID != kbID) {
			return types.ErrWikiClaimChanged
		}
		for _, opID := range uniqueOps {
			delOp := tx.Where(
				"id=? AND tenant_id=? AND scope=? AND scope_id=? AND task_type=? AND scope <> ?",
				opID, tenantID, types.TaskScopeKnowledgeBase, kbID,
				types.TypeWikiIngest, types.PersonalExactReceiptScope,
			)
			if hasOwner {
				stamp, ok := owner.Claims[opID]
				if !ok || stamp.IsZero() {
					return types.ErrWikiClaimChanged
				}
				delOp = delOp.Where("claimed_at=?", stamp)
			}
			res := delOp.Delete(&types.TaskPendingOp{})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				return types.ErrWikiClaimChanged
			}
			if clrErr := tx.Where(
				"tenant_id=? AND task_type=? AND scope=? AND scope_id=? AND op='retry' AND dedup_key=?",
				tenantID, WikiConflictRetryTaskType, WikiConflictRetryScope, kbID, wikiConflictDedupKey(opID),
			).Delete(&types.TaskPendingOp{}).Error; clrErr != nil {
				return clrErr
			}
		}
		for _, kid := range uniqueKIDs {
			if err := finalizeWikiSubtask(tx, tenantID, kbID, kid, finalizeAttempts[kid]); err != nil {
				return err
			}
		}
		return nil
	})
}

// finalizeWikiSubtask runs only inside the settlement transaction. Match
// FinalizeSubtask's positive-attempt fence after taking SetFinalizing's write
// lock, so a reparse that wins the lock cannot have its new counter drained.
// Attempt zero intentionally retains FinalizeSubtask's legacy unfenced behavior;
// historical tasks without attempt identity cannot distinguish a newer parse.
func finalizeWikiSubtask(tx *gorm.DB, tenantID uint64, kbID, kid string, attempt int) error {
	if attempt < 0 {
		return ErrWikiCheckpointConflict
	}
	locked := tx.Model(&types.Knowledge{}).
		Where("id=? AND tenant_id=? AND knowledge_base_id=?", kid, tenantID, kbID).
		UpdateColumn("pending_subtasks_count", gorm.Expr("pending_subtasks_count"))
	if locked.Error != nil {
		return locked.Error
	}
	if locked.RowsAffected != 1 {
		return nil // Missing, deleted, or outside this tenant/KB: never drain it.
	}
	if attempt > 0 {
		var latest int
		if err := tx.Model(&types.KnowledgeProcessingSpan{}).Where("knowledge_id=?", kid).
			Select("COALESCE(MAX(attempt), 0)").Scan(&latest).Error; err != nil {
			return err
		}
		if latest > attempt {
			return nil
		}
	}
	// Give each statement in finalizeSubtask a fresh clone of the scoped DB;
	// otherwise GORM retains the decrement's count>0 predicate on promotion.
	scoped := tx.Where("tenant_id=? AND knowledge_base_id=?", tenantID, kbID).Session(&gorm.Session{})
	_, err := finalizeSubtask(scoped, kid)
	return err
}

// ReleaseOwnedWikiPendingOp releases opID only while the caller's exact claim lease holds
// it, returning types.ErrWikiClaimChanged if another worker already reclaimed or removed it.
func ReleaseOwnedWikiPendingOp(
	ctx context.Context,
	repo interfaces.WikiPageRepository,
	tenantID uint64,
	kbID string,
	opID int64,
) error {
	if opID <= 0 || kbID == "" || tenantID == 0 {
		return types.ErrWikiClaimChanged
	}
	r, ok := repo.(*wikiPageRepository)
	if !ok || r == nil || r.db == nil {
		return ErrWikiCheckpointUnavailable
	}
	owner, hasOwner := types.WikiClaimOwnerFromContext(ctx)
	if !hasOwner {
		return nil
	}
	if owner.TenantID != tenantID || owner.KBID != kbID {
		return types.ErrWikiClaimChanged
	}
	stamp, ok := owner.Claims[opID]
	if !ok || stamp.IsZero() {
		return types.ErrWikiClaimChanged
	}
	res := r.db.WithContext(ctx).Model(&types.TaskPendingOp{}).
		Where("id=? AND tenant_id=? AND scope=? AND scope_id=? AND task_type=? AND claimed_at=?",
			opID, tenantID, types.TaskScopeKnowledgeBase, kbID, types.TypeWikiIngest, stamp).
		UpdateColumn("claimed_at", nil)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return types.ErrWikiClaimChanged
	}
	return nil
}

// ClearWikiConflictRetry removes sidecar conflict-retry rows strictly by exact opID
// with claim-ownership and optional version CAS checks. It never deletes budgets of
// other opIDs by knowledgeID or maxOpID.
func ClearWikiConflictRetry(
	ctx context.Context,
	repo interfaces.WikiPageRepository,
	tenantID uint64,
	kbID string,
	opIDs []int64,
	expectedVersions map[int64]int64,
) error {
	if len(opIDs) == 0 {
		return nil
	}
	r, ok := repo.(*wikiPageRepository)
	if !ok || r == nil || r.db == nil || kbID == "" || tenantID == 0 {
		return nil
	}
	uniqueOps := make([]int64, 0, len(opIDs))
	seen := make(map[int64]struct{}, len(opIDs))
	for _, id := range opIDs {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		uniqueOps = append(uniqueOps, id)
	}
	sort.Slice(uniqueOps, func(i, j int) bool { return uniqueOps[i] < uniqueOps[j] })
	if len(uniqueOps) == 0 {
		return nil
	}
	return privateWikiCheckpointDB(r.db.WithContext(ctx)).Transaction(func(tx *gorm.DB) error {
		owner, hasOwner := types.WikiClaimOwnerFromContext(ctx)
		if hasOwner && (owner.TenantID != tenantID || owner.KBID != kbID) {
			return types.ErrWikiClaimChanged
		}
		for _, opID := range uniqueOps {
			var opRow types.TaskPendingOp
			opErr := tx.Model(&types.TaskPendingOp{}).Select("id,claimed_at").
				Where("id=? AND tenant_id=? AND scope=? AND scope_id=? AND task_type=?",
					opID, tenantID, types.TaskScopeKnowledgeBase, kbID, types.TypeWikiIngest).
				Take(&opRow).Error
			if opErr != nil && !errors.Is(opErr, gorm.ErrRecordNotFound) {
				return opErr
			}
			if hasOwner {
				stamp, ok := owner.Claims[opID]
				if !ok || stamp.IsZero() {
					return types.ErrWikiClaimChanged
				}
				if opErr == nil && (opRow.ClaimedAt == nil || !opRow.ClaimedAt.Equal(stamp)) {
					return types.ErrWikiClaimChanged
				}
			} else if opErr == nil && opRow.ClaimedAt != nil {
				// Never clear the budget of an actively claimed op without holding its claim.
				return types.ErrWikiClaimChanged
			}

			var sidecar types.TaskPendingOp
			sidecarErr := tx.Model(&types.TaskPendingOp{}).Select("id,fail_count").
				Where("tenant_id=? AND task_type=? AND scope=? AND scope_id=? AND op='retry' AND dedup_key=?",
					tenantID, WikiConflictRetryTaskType, WikiConflictRetryScope, kbID, wikiConflictDedupKey(opID)).
				Take(&sidecar).Error
			if errors.Is(sidecarErr, gorm.ErrRecordNotFound) {
				continue
			}
			if sidecarErr != nil {
				return sidecarErr
			}
			delQ := tx.Where("id=? AND tenant_id=?", sidecar.ID, tenantID)
			if expVer, hasVer := expectedVersions[opID]; hasVer && expVer > 0 {
				delQ = delQ.Where("fail_count=?", expVer)
			} else {
				delQ = delQ.Where("fail_count=?", sidecar.FailCount)
			}
			res := delQ.Delete(&types.TaskPendingOp{})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				return types.ErrWikiClaimChanged
			}
		}
		return nil
	})
}
