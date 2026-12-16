package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestWikiConflictRetry_StaleAndDoubleOwnerCAS(t *testing.T) {
	db := setupTaskQueueTestDB(t)
	queue := NewTaskPendingOpsRepository(db)
	wikiRepo := NewWikiPageRepository(db)
	ctx := context.Background()

	op := makePendingOp("wiki:ingest", types.TaskScopeKnowledgeBase, "kb-1", "ingest", "doc-1",
		[]byte(`{"op":"ingest","knowledge_id":"doc-1"}`))
	require.NoError(t, queue.Enqueue(ctx, op))

	claimed, err := queue.ClaimBatch(ctx, "wiki:ingest", types.TaskScopeKnowledgeBase, "kb-1", 1,
		time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	require.NotNil(t, claimed[0].ClaimedAt)

	claim1 := *claimed[0].ClaimedAt
	owned1 := types.WithWikiClaimOwner(ctx, 1, "kb-1", map[int64]time.Time{op.ID: claim1})
	staleOwner := types.WithWikiClaimOwner(ctx, 1, "kb-1", map[int64]time.Time{op.ID: claim1.Add(-time.Minute)})
	wrongKB := types.WithWikiClaimOwner(ctx, 1, "kb-other", map[int64]time.Time{op.ID: claim1})

	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	_, _, err = RecordWikiConflictRetry(staleOwner, wikiRepo, 1, "kb-1", op.ID, "doc-1",
		"input_snapshot_changed", "rev-1", now)
	require.ErrorIs(t, err, types.ErrWikiClaimChanged)

	_, _, err = RecordWikiConflictRetry(wrongKB, wikiRepo, 1, "kb-1", op.ID, "doc-1",
		"input_snapshot_changed", "rev-1", now)
	require.ErrorIs(t, err, types.ErrWikiClaimChanged)

	// Valid owner records conflict #1 (15s backoff).
	state, exhausted, err := RecordWikiConflictRetry(owned1, wikiRepo, 1, "kb-1", op.ID, "doc-1",
		"input_snapshot_changed", "rev-1", now)
	require.NoError(t, err)
	require.False(t, exhausted)
	require.Equal(t, 1, state.ConflictCount)
	require.Equal(t, now.Add(15*time.Second), state.NextEligibleAt)

	// Double-recording under the exact same claim timestamp is idempotent and must not double-count.
	state2, exhausted2, err := RecordWikiConflictRetry(owned1, wikiRepo, 1, "kb-1", op.ID, "doc-1",
		"input_snapshot_changed", "rev-1", now.Add(time.Second))
	require.NoError(t, err)
	require.False(t, exhausted2)
	require.Equal(t, 1, state2.ConflictCount)

	// Business fail_count and payload on the original ingest row must stay untouched.
	var stored types.TaskPendingOp
	require.NoError(t, db.Where("id=?", op.ID).Take(&stored).Error)
	require.Equal(t, 0, stored.FailCount)
	require.JSONEq(t, `{"op":"ingest","knowledge_id":"doc-1"}`, string(stored.Payload))
}

// settlementFixture supplies an old op/claim whose pre-transaction attempt is 1.
func settlementFixture(t *testing.T, db *gorm.DB) (context.Context, int64) {
	t.Helper()
	if db.Name() == "sqlite" {
		require.NoError(t, db.Exec(knowledgeFinalizingTestDDL).Error)
	}
	require.NoError(t, db.Exec(
		`CREATE TABLE IF NOT EXISTS knowledge_processing_spans (knowledge_id TEXT, attempt INTEGER)`,
	).Error)
	require.NoError(t, db.Exec(
		`INSERT INTO knowledges (id,tenant_id,knowledge_base_id,parse_status,pending_subtasks_count) `+
			`VALUES ('doc-1',1,'kb-1','finalizing',1)`,
	).Error)
	require.NoError(t, db.Exec(`INSERT INTO knowledge_processing_spans VALUES ('doc-1',1)`).Error)
	stamp := time.Now().UTC().Truncate(time.Microsecond)
	op := makePendingOp(
		types.TypeWikiIngest, types.TaskScopeKnowledgeBase, "kb-1", "ingest", "doc-1",
		[]byte(`{"knowledge_id":"doc-1","attempt":1}`),
	)
	op.ClaimedAt = &stamp
	require.NoError(t, db.Create(op).Error)
	payload, err := json.Marshal(
		WikiConflictRetryState{Version: 6, OpID: op.ID, KnowledgeID: "doc-1", ConflictCount: 6},
	)
	require.NoError(t, err)
	require.NoError(t, db.Create(&types.TaskPendingOp{
		TenantID: 1, TaskType: WikiConflictRetryTaskType, Scope: WikiConflictRetryScope,
		ScopeID: "kb-1", Op: "retry", DedupKey: wikiConflictDedupKey(op.ID), Payload: payload, FailCount: 6,
	}).Error)
	return types.WithWikiClaimOwner(context.Background(), 1, "kb-1", map[int64]time.Time{op.ID: stamp}), op.ID
}

func settleFixture(ctx context.Context, db *gorm.DB, opID int64, exhausted bool, attempt int) error {
	if exhausted {
		return SettleExhaustedWikiConflict(
			ctx, NewWikiPageRepository(db), NewTaskDeadLetterRepository(db), 1, "kb-1", opID, 6,
			&types.TaskDeadLetter{
				TenantID: 1, TaskType: types.TypeWikiIngest, Scope: types.TaskScopeKnowledgeBase,
				ScopeID: "kb-1", RelatedID: "doc-1", FailCount: 6,
			}, "doc-1", attempt,
		)
	}
	return SettleConsumedWikiPendingOps(
		ctx, NewWikiPageRepository(db), 1, "kb-1", []int64{opID}, map[string]int{"doc-1": attempt},
	)
}

func assertSettlementKnowledge(t *testing.T, db *gorm.DB, count int, status string) {
	t.Helper()
	var row struct {
		PendingSubtasksCount int
		ParseStatus          string
	}
	require.NoError(t, db.Table("knowledges").Where("id=?", "doc-1").Take(&row).Error)
	require.Equal(t, count, row.PendingSubtasksCount)
	require.Equal(t, status, row.ParseStatus)
}

func TestWikiSettlementAttemptFence(t *testing.T) {
	for _, exhausted := range []bool{false, true} {
		for _, tc := range []struct {
			name            string
			attempt, latest int
			tenant          uint64
			kb              string
			drains          bool
		}{
			{"current", 1, 1, 1, "kb-1", true},
			{"superseded", 1, 2, 1, "kb-1", false},
			{"legacy_zero_unfenced", 0, 2, 1, "kb-1", true},
			{"other_tenant", 1, 1, 2, "kb-1", false},
			{"other_kb", 1, 1, 1, "kb-other", false},
			{"legacy_other_tenant", 0, 1, 2, "kb-1", false},
			{"legacy_other_kb", 0, 1, 1, "kb-other", false},
		} {
			t.Run(fmt.Sprintf("archive_%v/%s", exhausted, tc.name), func(t *testing.T) {
				db := setupTaskQueueTestDB(t)
				ctx, id := settlementFixture(t, db)
				require.NoError(t, db.Exec(
					`UPDATE knowledges SET tenant_id=?, knowledge_base_id=?`, tc.tenant, tc.kb,
				).Error)
				require.NoError(t, db.Exec(
					`INSERT INTO knowledge_processing_spans VALUES ('doc-1',?)`, tc.latest,
				).Error)
				require.NoError(t, settleFixture(ctx, db, id, exhausted, tc.attempt))
				if tc.drains {
					assertSettlementKnowledge(t, db, 0, "completed")
				} else {
					assertSettlementKnowledge(t, db, 1, "finalizing")
				}
				var remaining int64
				require.NoError(t, db.Model(&types.TaskPendingOp{}).Count(&remaining).Error)
				require.Zero(t, remaining)
			})
		}
	}
}

func TestWikiSettlementDeadLetterRollback(t *testing.T) {
	db := setupTaskQueueTestDB(t)
	ctx, id := settlementFixture(t, db)
	injected := errors.New("pending delete failed after native DL insert")
	insertObserved := false
	require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register(
		"test:pending_delete_failure", func(tx *gorm.DB) {
			if tx.Statement.Table != "task_pending_ops" {
				return
			}
			var count int64
			if err := tx.Session(&gorm.Session{NewDB: true}).
				Model(&types.TaskDeadLetter{}).Count(&count).Error; err != nil {
				_ = tx.AddError(err)
				return
			}
			insertObserved = count == 1
			_ = tx.AddError(injected)
		}))
	require.ErrorIs(t, settleFixture(ctx, db, id, true, 1), injected)
	require.True(t, insertObserved, "native DL insert must succeed before injected delete failure")
	var count int64
	require.NoError(t, db.Model(&types.TaskDeadLetter{}).Count(&count).Error)
	require.Zero(t, count)
	require.NoError(t, db.Model(&types.TaskPendingOp{}).Count(&count).Error)
	require.EqualValues(t, 2, count, "pending row and exact sidecar must roll back")
	assertSettlementKnowledge(t, db, 1, "finalizing")
}

func TestWikiSettlementStaleClaimAndVersionFence(t *testing.T) {
	for _, exhausted := range []bool{false, true} {
		t.Run(fmt.Sprintf("archive_%v", exhausted), func(t *testing.T) {
			db := setupTaskQueueTestDB(t)
			ctx, id := settlementFixture(t, db)
			owner, ok := types.WikiClaimOwnerFromContext(ctx)
			require.True(t, ok)
			stale := types.WithWikiClaimOwner(
				context.Background(), 1, "kb-1",
				map[int64]time.Time{id: owner.Claims[id].Add(-time.Minute)},
			)
			require.ErrorIs(t, settleFixture(stale, db, id, exhausted, 1), types.ErrWikiClaimChanged)
			if exhausted {
				require.ErrorIs(t, SettleExhaustedWikiConflict(
					ctx, NewWikiPageRepository(db), NewTaskDeadLetterRepository(db), 1, "kb-1", id, 7,
					&types.TaskDeadLetter{TenantID: 1, TaskType: types.TypeWikiIngest}, "doc-1", 1,
				), types.ErrWikiClaimChanged)
			}
			var count int64
			require.NoError(t, db.Model(&types.TaskDeadLetter{}).Count(&count).Error)
			require.Zero(t, count)
			require.NoError(t, db.Model(&types.TaskPendingOp{}).Count(&count).Error)
			require.EqualValues(t, 2, count)
			assertSettlementKnowledge(t, db, 1, "finalizing")
		})
	}
}

type unsupportedWikiDeadLetter struct {
	interfaces.TaskDeadLetterRepository
	inserted bool
}

func (r *unsupportedWikiDeadLetter) Insert(context.Context, *types.TaskDeadLetter) error {
	r.inserted = true
	return nil
}

func TestWikiSettlementRejectsNonTransactionalDeadLetter(t *testing.T) {
	db := setupTaskQueueTestDB(t)
	ctx, id := settlementFixture(t, db)
	wrapper := &unsupportedWikiDeadLetter{TaskDeadLetterRepository: NewTaskDeadLetterRepository(db)}
	err := SettleExhaustedWikiConflict(
		ctx, NewWikiPageRepository(db), wrapper, 1, "kb-1", id, 6,
		&types.TaskDeadLetter{}, "doc-1", 1,
	)
	require.ErrorIs(t, err, ErrWikiCheckpointUnavailable)
	require.False(t, wrapper.inserted)
	assertSettlementKnowledge(t, db, 1, "finalizing")
}

func TestWikiSettlementPostgresReparseWins(t *testing.T) {
	dsn := os.Getenv("WIKI_SETTLEMENT_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires isolated PostgreSQL WIKI_SETTLEMENT_POSTGRES_DSN")
	}
	for _, exhausted := range []bool{false, true} {
		t.Run(fmt.Sprintf("archive_%v", exhausted), func(t *testing.T) {
			admin, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
			require.NoError(t, err)
			adminSQL, err := admin.DB()
			require.NoError(t, err)
			t.Cleanup(func() { _ = adminSQL.Close() })
			schema := fmt.Sprintf("wiki_settlement_%d", time.Now().UnixNano())
			require.NoError(t, admin.Exec("CREATE SCHEMA "+schema).Error)
			t.Cleanup(func() { require.NoError(t, admin.Exec("DROP SCHEMA "+schema+" CASCADE").Error) })
			parsed, err := url.Parse(dsn)
			require.NoError(t, err)
			query := parsed.Query()
			query.Set("search_path", schema)
			parsed.RawQuery = query.Encode()
			db, err := gorm.Open(postgres.Open(parsed.String()), &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { _ = sqlDB.Close() })
			require.NoError(t, db.AutoMigrate(&types.TaskPendingOp{}, &types.TaskDeadLetter{}))
			require.NoError(t, db.Exec(
				`CREATE TABLE knowledges (id TEXT PRIMARY KEY, tenant_id BIGINT, `+
					`knowledge_base_id TEXT, parse_status TEXT, pending_subtasks_count INTEGER, `+
					`error_message TEXT, processed_at TIMESTAMPTZ, updated_at TIMESTAMPTZ, deleted_at TIMESTAMPTZ)`,
			).Error)
			ctx, id := settlementFixture(t, db)
			// The service already captured attempt 1. Pause immediately before
			// settlement takes the knowledge lock; a real second connection opens
			// attempt 2 and seeds its counter under the same write lock first.
			beforeLock, resume := make(chan struct{}), make(chan struct{})
			var pauseOnce sync.Once
			require.NoError(t, db.Callback().Update().Before("gorm:update").Register(
				"test:before_knowledge_lock", func(tx *gorm.DB) {
					if tx.Statement.Table == "knowledges" {
						pauseOnce.Do(func() { close(beforeLock); <-resume })
					}
				}))
			done := make(chan error, 1)
			go func() { done <- settleFixture(ctx, db, id, exhausted, 1) }()
			select {
			case <-beforeLock:
			case <-time.After(10 * time.Second):
				close(resume)
				t.Fatal("settlement did not reach knowledge lock")
			}
			reparseErr := db.Transaction(func(tx *gorm.DB) error {
				if err := tx.Exec(
					`UPDATE knowledges SET pending_subtasks_count=2,parse_status='finalizing' WHERE id='doc-1'`,
				).Error; err != nil {
					return err
				}
				return tx.Exec(`INSERT INTO knowledge_processing_spans VALUES ('doc-1',2)`).Error
			})
			close(resume)
			require.NoError(t, reparseErr)
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(10 * time.Second):
				t.Fatal("settlement blocked")
			}
			assertSettlementKnowledge(t, db, 2, "finalizing")
			var remaining int64
			require.NoError(t, db.Model(&types.TaskPendingOp{}).Count(&remaining).Error)
			require.Zero(t, remaining)
			require.NoError(t, db.Model(&types.TaskDeadLetter{}).Count(&remaining).Error)
			if exhausted {
				require.EqualValues(t, 1, remaining)
			} else {
				require.Zero(t, remaining)
			}
		})
	}
}

func TestWikiConflictRetry_EarlyRetryBackoffCapAndCleanup(t *testing.T) {
	db := setupTaskQueueTestDB(t)
	queue := NewTaskPendingOpsRepository(db)
	wikiRepo := NewWikiPageRepository(db)
	ctx := context.Background()

	op := makePendingOp("wiki:ingest", types.TaskScopeKnowledgeBase, "kb-1", "ingest", "doc-1",
		[]byte(`{"op":"ingest","knowledge_id":"doc-1"}`))
	require.NoError(t, queue.Enqueue(ctx, op))

	base := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	expectedBackoffs := []time.Duration{
		15 * time.Second,
		30 * time.Second,
		60 * time.Second,
		60 * time.Second,
		60 * time.Second,
	}

	for i, wantBackoff := range expectedBackoffs {
		claimed, err := queue.ClaimBatch(ctx, "wiki:ingest", types.TaskScopeKnowledgeBase, "kb-1", 1,
			time.Now().Add(-time.Hour))
		require.NoError(t, err)
		require.Len(t, claimed, 1)
		owned := types.WithWikiClaimOwner(ctx, 1, "kb-1", map[int64]time.Time{op.ID: *claimed[0].ClaimedAt})

		at := base.Add(time.Duration(i) * 2 * time.Minute)
		state, exhausted, err := RecordWikiConflictRetry(owned, wikiRepo, 1, "kb-1", op.ID, "doc-1",
			"input_snapshot_changed", "rev-a", at)
		require.NoError(t, err)
		require.False(t, exhausted)
		require.Equal(t, i+1, state.ConflictCount)
		require.Equal(t, at.Add(wantBackoff), state.NextEligibleAt)

		// Early re-delivery before NextEligibleAt is blocked without touching count.
		eligible, nextAt, _, err := CheckWikiConflictRetryEligibility(ctx, wikiRepo, 1, "kb-1", op.ID,
			at.Add(wantBackoff-time.Second))
		require.NoError(t, err)
		require.False(t, eligible)
		require.Equal(t, at.Add(wantBackoff), nextAt)

		// Once NextEligibleAt passes, re-delivery is eligible again.
		eligible, _, _, err = CheckWikiConflictRetryEligibility(ctx, wikiRepo, 1, "kb-1", op.ID,
			at.Add(wantBackoff))
		require.NoError(t, err)
		require.True(t, eligible)

		require.NoError(t, queue.ReleaseByIDs(owned, []int64{op.ID}))
		// Ensure distinct claimed_at timestamp for next claim cycle in SQLite.
		time.Sleep(2 * time.Millisecond)
	}

	// 6th conflict exhausts the separate conflict retry cap (WikiMaxConflictRetries=5).
	claimed, err := queue.ClaimBatch(ctx, "wiki:ingest", types.TaskScopeKnowledgeBase, "kb-1", 1,
		time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	owned := types.WithWikiClaimOwner(ctx, 1, "kb-1", map[int64]time.Time{op.ID: *claimed[0].ClaimedAt})
	state, exhausted, err := RecordWikiConflictRetry(owned, wikiRepo, 1, "kb-1", op.ID, "doc-1",
		"page_version_conflict", "rev-b", base.Add(20*time.Minute))
	require.NoError(t, err)
	require.True(t, exhausted)
	require.Equal(t, WikiMaxConflictRetries+1, state.ConflictCount)
	require.Equal(t, "rev-b", state.SourceRevision)

	// CheckWikiConflictRetryEligibility must never admit an exhausted row even after backoff expires.
	eligible, _, eligState, err := CheckWikiConflictRetryEligibility(ctx, wikiRepo, 1, "kb-1", op.ID,
		base.Add(24*time.Hour))
	require.NoError(t, err)
	require.False(t, eligible)
	require.True(t, IsWikiConflictExhausted(eligState))
	require.Equal(t, WikiMaxConflictRetries+1, eligState.ConflictCount)

	// Business fail_count stayed 0 throughout all conflict retries.
	var stored types.TaskPendingOp
	require.NoError(t, db.Where("id=?", op.ID).Take(&stored).Error)
	require.Equal(t, 0, stored.FailCount)

	// Verify sidecar row exists and ClearWikiConflictRetry cleans it up strictly under owner + version CAS.
	var sidecarCount int64
	require.NoError(t, db.Model(&types.TaskPendingOp{}).
		Where("scope=? AND scope_id=? AND task_type=?", WikiConflictRetryScope, "kb-1", WikiConflictRetryTaskType).
		Count(&sidecarCount).Error)
	require.EqualValues(t, 1, sidecarCount)

	// Unowned clear must refuse while op is actively claimed.
	require.ErrorIs(t, ClearWikiConflictRetry(ctx, wikiRepo, 1, "kb-1", []int64{op.ID}, nil),
		types.ErrWikiClaimChanged)
	// Version mismatch CAS must refuse.
	require.ErrorIs(t, ClearWikiConflictRetry(owned, wikiRepo, 1, "kb-1", []int64{op.ID},
		map[int64]int64{op.ID: state.Version + 99}), types.ErrWikiClaimChanged)
	// Exact owner + version CAS succeeds.
	require.NoError(t, ClearWikiConflictRetry(owned, wikiRepo, 1, "kb-1", []int64{op.ID},
		map[int64]int64{op.ID: state.Version}))
	require.NoError(t, db.Model(&types.TaskPendingOp{}).
		Where("scope=? AND scope_id=? AND task_type=?", WikiConflictRetryScope, "kb-1", WikiConflictRetryTaskType).
		Count(&sidecarCount).Error)
	require.Zero(t, sidecarCount)
	_ = json.RawMessage{}
}

const knowledgeFinalizingTestDDL = `
CREATE TABLE IF NOT EXISTS knowledges (
    id                     TEXT PRIMARY KEY,
    tenant_id              INTEGER DEFAULT 1,
    knowledge_base_id      TEXT DEFAULT 'kb-1',
    parse_status           TEXT,
    pending_subtasks_count INTEGER DEFAULT 0,
    error_message          TEXT,
    processed_at           DATETIME,
    updated_at             DATETIME,
    deleted_at             DATETIME
);
`

func TestWikiConflictRetry_AtomicSettlementAndStaleOwnerFencing(t *testing.T) {
	db := setupTaskQueueTestDB(t)
	require.NoError(t, db.Exec(knowledgeFinalizingTestDDL).Error)
	require.NoError(t, db.Exec(
		`INSERT INTO knowledges (id, parse_status, pending_subtasks_count) VALUES ('doc-1', 'finalizing', 1)`,
	).Error)
	queue := NewTaskPendingOpsRepository(db)
	dlRepo := NewTaskDeadLetterRepository(db)
	wikiRepo := NewWikiPageRepository(db)
	ctx := context.Background()

	op1 := makePendingOp("wiki:ingest", types.TaskScopeKnowledgeBase, "kb-1", "ingest", "doc-1",
		[]byte(`{"op":"ingest","knowledge_id":"doc-1"}`))
	require.NoError(t, queue.Enqueue(ctx, op1))

	base := time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC)

	// Advance op1 to exhausted conflict count = 6 under claim1.
	var claim1 time.Time
	for i := 0; i <= WikiMaxConflictRetries; i++ {
		claimed, err := queue.ClaimBatch(ctx, "wiki:ingest", types.TaskScopeKnowledgeBase, "kb-1", 1,
			time.Now().Add(-time.Hour))
		require.NoError(t, err)
		require.NotEmpty(t, claimed)
		claim1 = *claimed[0].ClaimedAt
		ownedA := types.WithWikiClaimOwner(ctx, 1, "kb-1", map[int64]time.Time{op1.ID: claim1})
		_, _, err = RecordWikiConflictRetry(ownedA, wikiRepo, 1, "kb-1", op1.ID, "doc-1",
			"input_snapshot_changed", "rev-a", base.Add(time.Duration(i)*2*time.Minute))
		require.NoError(t, err)
		if i < WikiMaxConflictRetries {
			require.NoError(t, ReleaseOwnedWikiPendingOp(ownedA, wikiRepo, 1, "kb-1", op1.ID))
			time.Sleep(2 * time.Millisecond)
		}
	}
	staleOwnedA := types.WithWikiClaimOwner(ctx, 1, "kb-1", map[int64]time.Time{op1.ID: claim1})

	// Enqueue a newer op2 for the same doc-1 and seed its active conflict budget under worker B.
	op2 := makePendingOp("wiki:ingest", types.TaskScopeKnowledgeBase, "kb-1", "ingest", "doc-1",
		[]byte(`{"op":"ingest","knowledge_id":"doc-1"}`))
	require.NoError(t, queue.Enqueue(ctx, op2))
	require.NoError(t, ReleaseOwnedWikiPendingOp(staleOwnedA, wikiRepo, 1, "kb-1", op1.ID))
	time.Sleep(2 * time.Millisecond)
	claimed2, err := queue.ClaimBatch(ctx, "wiki:ingest", types.TaskScopeKnowledgeBase, "kb-1", 2,
		time.Now().Add(-time.Hour))
	require.NoError(t, err)
	claimMap2 := make(map[int64]time.Time, len(claimed2))
	for _, c := range claimed2 {
		if c.ClaimedAt != nil {
			claimMap2[c.ID] = *c.ClaimedAt
		}
	}
	op1ClaimB := claimMap2[op1.ID]
	op2Claim := claimMap2[op2.ID]
	require.False(t, op1ClaimB.IsZero())
	require.False(t, op2Claim.IsZero())
	ownedB := types.WithWikiClaimOwner(ctx, 1, "kb-1", claimMap2)
	_, _, err = RecordWikiConflictRetry(ownedB, wikiRepo, 1, "kb-1", op2.ID, "doc-1",
		"input_snapshot_changed", "rev-b", base)
	require.NoError(t, err)

	// Worker B records its own observation on op1; ConflictCount stays at 6 without inflating beyond exhaustion.
	stateB, exhaustedB, err := RecordWikiConflictRetry(ownedB, wikiRepo, 1, "kb-1", op1.ID, "doc-1",
		"input_snapshot_changed", "rev-a", base.Add(25*time.Minute))
	require.NoError(t, err)
	require.True(t, exhaustedB)
	require.Equal(t, WikiMaxConflictRetries+1, stateB.ConflictCount)

	// Stale worker A must be fenced out of ClearWikiConflictRetry, ReleaseOwnedWikiPendingOp,
	// SettleConsumedWikiPendingOps (even if DeleteByIDs would delete 0 rows), and SettleExhaustedWikiConflict.
	require.ErrorIs(t, ClearWikiConflictRetry(staleOwnedA, wikiRepo, 1, "kb-1", []int64{op1.ID}, nil),
		types.ErrWikiClaimChanged)
	require.ErrorIs(t, ReleaseOwnedWikiPendingOp(staleOwnedA, wikiRepo, 1, "kb-1", op1.ID),
		types.ErrWikiClaimChanged)
	require.ErrorIs(t, SettleConsumedWikiPendingOps(staleOwnedA, wikiRepo, 1, "kb-1",
		[]int64{op1.ID}, map[string]int{"doc-1": 0}), types.ErrWikiClaimChanged)
	require.ErrorIs(t, SettleExhaustedWikiConflict(staleOwnedA, wikiRepo, dlRepo, 1, "kb-1", op1.ID,
		stateB.Version, &types.TaskDeadLetter{
			TenantID: 1, TaskType: "wiki:ingest", Scope: types.TaskScopeKnowledgeBase,
			ScopeID: "kb-1", RelatedID: "doc-1", LastError: WikiConflictExhaustedCode, FailCount: stateB.ConflictCount,
		}, "doc-1", 0), types.ErrWikiClaimChanged)

	// Nothing changed for worker B or doc-1 finalizing state.
	dls, _, err := dlRepo.ListByScope(ctx, types.TaskScopeKnowledgeBase, "kb-1", "", 10)
	require.NoError(t, err)
	require.Empty(t, dls)
	var subCount int
	var parseStatus string
	require.NoError(t, db.Table("knowledges").Select("pending_subtasks_count").
		Where("id='doc-1'").Scan(&subCount).Error)
	require.NoError(t, db.Table("knowledges").Select("parse_status").Where("id='doc-1'").Scan(&parseStatus).Error)
	require.Equal(t, 1, subCount)
	require.Equal(t, "finalizing", parseStatus)

	// Valid owner B completes atomic exhausted settlement -> archives DL, drops op1 + op1 sidecar, and releases slot.
	require.NoError(t, SettleExhaustedWikiConflict(ownedB, wikiRepo, dlRepo, 1, "kb-1", op1.ID,
		stateB.Version, &types.TaskDeadLetter{
			TenantID: 1, TaskType: "wiki:ingest", Scope: types.TaskScopeKnowledgeBase,
			ScopeID: "kb-1", RelatedID: "doc-1", LastError: WikiConflictExhaustedCode, FailCount: stateB.ConflictCount,
		}, "doc-1", 0))

	// Explicitly clearing another op3 for doc-1 must NEVER delete op2's live/newer sidecar budget.
	op3 := makePendingOp("wiki:ingest", types.TaskScopeKnowledgeBase, "kb-1", "ingest", "doc-1",
		[]byte(`{"op":"ingest","knowledge_id":"doc-1"}`))
	require.NoError(t, queue.Enqueue(ctx, op3))
	require.NoError(t, ClearWikiConflictRetry(ctx, wikiRepo, 1, "kb-1", []int64{op3.ID}, nil))
	_, _, op2State, err := CheckWikiConflictRetryEligibility(ctx, wikiRepo, 1, "kb-1", op2.ID, base)
	require.NoError(t, err)
	require.NotNil(t, op2State)
	require.Equal(t, 1, op2State.ConflictCount)

	dls, _, err = dlRepo.ListByScope(ctx, types.TaskScopeKnowledgeBase, "kb-1", "", 10)
	require.NoError(t, err)
	require.Len(t, dls, 1)
	var op1Count int64
	require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=?", op1.ID).Count(&op1Count).Error)
	require.Zero(t, op1Count)
	require.NoError(t, db.Table("knowledges").Select("pending_subtasks_count").
		Where("id='doc-1'").Scan(&subCount).Error)
	require.Equal(t, 0, subCount)
	// op2 sidecar budget remains untouched!
	_, _, op2After, err := CheckWikiConflictRetryEligibility(ctx, wikiRepo, 1, "kb-1", op2.ID, base)
	require.NoError(t, err)
	require.NotNil(t, op2After)
	require.Equal(t, 1, op2After.ConflictCount)
}
