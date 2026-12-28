package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type reparseRaceActor struct{}

func TestReparseOriginalPendingPostgresFence(t *testing.T) {
	db := reparseCleanupPG(t)
	for _, mode := range []string{
		"claimed_first", "cleanup_first", "late_batch", "prepare_rollback",
		"prepare_commit_lost",
	} {
		t.Run(mode, func(t *testing.T) {
			r, k, ctx := newReparseRaceFixture(t, db)
			k.PendingSubtasksCount = 1
			require.NoError(t, db.Model(&types.Knowledge{}).
				Where("id=?", k.ID).Update("pending_subtasks_count", 1).Error)
			payload, _ := json.Marshal(map[string]any{"knowledge_id": k.ID, "attempt": 1, "op": "ingest"})
			op := types.TaskPendingOp{
				TenantID: k.TenantID, TaskType: types.TypeWikiIngest,
				Scope: types.TaskScopeKnowledgeBase, ScopeID: k.KnowledgeBaseID, DedupKey: k.ID, Op: "ingest",
				Payload: payload, EnqueuedAt: time.Now().UTC(),
			}
			pending := &taskPendingOpsRepository{db: db}
			require.NoError(t, pending.Enqueue(ctx, &op))
			var original types.TaskPendingOp
			require.NoError(t, db.First(&original, op.ID).Error)
			if mode == "claimed_first" {
				claimed, err := pending.ClaimKnowledge(ctx, types.TypeWikiIngest, types.TaskScopeKnowledgeBase,
					k.KnowledgeBaseID, k.ID, time.Now().Add(-time.Hour))
				require.NoError(t, err)
				require.Len(t, claimed, 1)
				require.NotNil(t, claimed[0].ClaimedAt)
				_, err = r.PrepareReparseCleanup(ctx, k, 1, strings.Repeat("a", 64))
				require.ErrorIs(t, err, types.ErrReparseCleanupReview)
				var count int64
				require.NoError(t, db.Model(&types.TaskPendingOp{}).
					Where("id=? AND claimed_at IS NOT NULL", op.ID).Count(&count).Error)
				require.EqualValues(t, 1, count)
				return
			}
			if mode == "prepare_rollback" {
				require.NoError(t, db.Exec("CREATE OR REPLACE FUNCTION synthetic_reparse_refuse_scrub() RETURNS tr"+
					"igger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic scrub re"+"fusal'; END $$").Error)
				require.NoError(t, db.
					Exec(fmt.Sprintf("CREATE TRIGGER synthetic_reparse_refuse_scrub BEFORE DELETE ON task_pe"+
						"nding_ops FOR EACH ROW WHEN (OLD.id=%d) EXECUTE FUNCTION synthetic_rep"+
						"arse_refuse_scrub()", op.ID)).Error)
				_, err := r.PrepareReparseCleanup(ctx, k, 1, strings.Repeat("a", 64))
				require.ErrorContains(t, err, "synthetic scrub refusal")
				var found types.TaskPendingOp
				require.NoError(t, db.First(&found, op.ID).Error)
				require.Equal(t, original, found)
				var count int64
				require.NoError(t, db.Model(&types.KnowledgeReparseCleanup{}).
					Where("knowledge_id=?", k.ID).Count(&count).Error)
				require.Zero(t, count)
				require.NoError(t, db.Exec("DROP TRIGGER synthetic_reparse_refuse_scrub ON task_pending_ops").Error)
				return
			}
			var run *types.KnowledgeReparseCleanup
			var err error
			if mode == "prepare_commit_lost" {
				pool, e := db.DB()
				require.NoError(t, e)
				armed := &atomic.Bool{}
				armed.Store(true)
				faultDB := db.Session(&gorm.Session{NewDB: true})
				faultDB.Statement = &gorm.Statement{DB: faultDB, Context: ctx, ConnPool: &legacyAckLossPool{
					DB:    pool,
					armed: armed,
				}}
				run, err = (&knowledgeRepository{db: faultDB}).PrepareReparseCleanup(ctx, k, 1, strings.Repeat("a", 64))
				require.ErrorContains(t, err, "acknowledgement loss AFTER real PostgreSQL COMMIT")
				require.False(t, armed.Load())
				var saved types.KnowledgeReparseCleanup
				require.NoError(t, db.First(&saved, "id=?", run.ID).Error)
				require.Equal(t, "prepared", saved.State)
				require.Equal(t, run.Owner, saved.Owner)
				require.Equal(t, run.Snapshot, saved.Snapshot)
				_, again := r.PrepareReparseCleanup(ctx, k, 1, strings.Repeat("a", 64))
				require.ErrorIs(t, again, types.ErrReparseCleanupReview)
			} else {
				run, err = r.PrepareReparseCleanup(ctx, k, 1, strings.Repeat("a", 64))
				require.NoError(t, err)
			}
			var retained []types.ReparseOriginalOp
			require.NoError(t, json.Unmarshal(run.OriginalOps, &retained))
			require.Len(t, retained, 1)
			require.Equal(t, original.ID, retained[0].Row.ID)
			require.Equal(t, []byte(original.Payload), retained[0].PayloadBytes)
			require.Nil(t, retained[0].Row.ClaimedAt)
			late := op
			late.ID = 0
			if mode == "late_batch" {
				brother := late
				brother.DedupKey = uuid.NewString()
				brother.Payload = []byte(`{}`)
				accepted, e := pending.EnqueueBatchIfKnowledgeBaseActive(ctx, []*types.TaskPendingOp{&brother, &late})
				require.False(t, accepted)
				require.ErrorIs(t, e, types.ErrReparseCleanupReview)
			} else {
				require.ErrorIs(t, pending.Enqueue(ctx, &late), types.ErrReparseCleanupReview)
			}
			claimed, e := pending.ClaimKnowledge(ctx, types.TypeWikiIngest, types.TaskScopeKnowledgeBase,
				k.KnowledgeBaseID, k.ID, time.Now().Add(-time.Hour))
			require.NoError(t, e)
			require.Empty(t, claimed)
			var count int64
			require.NoError(t, db.Model(&types.TaskPendingOp{}).
				Where("scope_id=?", k.KnowledgeBaseID).Count(&count).Error)
			require.Zero(t, count)
			var doc types.Knowledge
			require.NoError(t, db.First(&doc, "id=?", k.ID).Error)
			require.Equal(t, ReparseCleanupSnapshot(k), ReparseCleanupSnapshot(&doc))
			var tenant types.Tenant
			require.NoError(t, db.First(&tenant, k.TenantID).Error)
			require.EqualValues(t, 100, tenant.StorageUsed)
		})
	}
}

func TestReparseRootAndCleanupPostgresFence(t *testing.T) {
	db := reparseCleanupPG(t)
	for _, order := range []string{"root_first", "cleanup_first", "active_root_no_op"} {
		t.Run(order, func(t *testing.T) {
			r, k, ctx := newReparseRaceFixture(t, db)
			if order == "active_root_no_op" {
				require.NoError(t, db.Model(&types.KnowledgeProcessingSpan{}).
					Where("knowledge_id=?", k.ID).Update("status", types.SpanStatusRunning).Error)
				_, err := r.PrepareReparseCleanup(ctx, k, 1, strings.Repeat("a", 64))
				require.ErrorIs(t, err, types.ErrReparseCleanupReview)
				var count int64
				require.NoError(t, db.Model(&types.KnowledgeReparseCleanup{}).
					Where("knowledge_id=?", k.ID).Count(&count).Error)
				require.Zero(t, count)
				return
			}
			ownerActor, waiterActor := "root", "cleanup"
			if order == "cleanup_first" {
				ownerActor, waiterActor = "cleanup", "root"
			}
			ownerPID, waiterPID := make(chan int, 1), make(chan int, 1)
			release := make(chan struct{})
			var releaseOnce, ownerOnce, waiterOnce sync.Once
			unlock := func() { releaseOnce.Do(func() { close(release) }) }
			defer unlock()
			rootCtx, cancelRoot := context.WithTimeout(context.WithValue(ctx, reparseRaceActor{}, "root"),
				15*time.Second)
			defer cancelRoot()
			cleanupCtx, cancelCleanup := context.WithTimeout(context.WithValue(ctx, reparseRaceActor{}, "cleanup"),
				15*time.Second)
			defer cancelCleanup()
			name := "reparse-race-" + uuid.NewString()
			require.NoError(t, db.Callback().Create().Before("gorm:create").Register(name, func(tx *gorm.DB) {
				actor, _ := tx.Statement.Context.Value(reparseRaceActor{}).(string)
				target := (actor == "root" && tx.Statement.Table == "knowledge_processing_spans") ||
					(actor == "cleanup" && tx.Statement.Table == "knowledge_reparse_cleanups")
				if actor != ownerActor || !target {
					return
				}
				ownerOnce.Do(func() {
					var pid int
					if err := tx.Statement.ConnPool.QueryRowContext(tx.Statement.Context, "SELECT pg_backend_pid()").
						Scan(&pid); err != nil {
						_ = tx.AddError(err)
						return
					}
					ownerPID <- pid
					select {
					case <-release:
					case <-tx.Statement.Context.Done():
						_ = tx.AddError(tx.Statement.Context.Err())
					}
				})
			}))
			defer func() { assert.NoError(t, db.Callback().Create().Remove(name)) }()
			require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register(name, func(tx *gorm.DB) {
				actor, _ := tx.Statement.Context.Value(reparseRaceActor{}).(string)
				if actor != waiterActor || !strings.Contains(tx.Statement.SQL.String(), "pg_advisory_xact_lock") {
					return
				}
				waiterOnce.Do(func() {
					var pid int
					if err := tx.Statement.ConnPool.QueryRowContext(tx.Statement.Context, "SELECT pg_backend_pid()").
						Scan(&pid); err != nil {
						_ = tx.AddError(err)
						return
					}
					waiterPID <- pid
				})
			}))
			defer func() { assert.NoError(t, db.Callback().Raw().Remove(name)) }()
			roots := &knowledgeSpanRepository{db: db}
			rootResult, cleanupResult := make(chan error, 1), make(chan error, 1)
			var workers sync.WaitGroup
			startRoot := func() {
				workers.Add(1)
				go func() {
					defer workers.Done()
					_, err := roots.CreateRootAttempt(rootCtx, &types.KnowledgeProcessingSpan{
						KnowledgeID: k.ID,
						SpanID:      uuid.NewString(), Kind: types.SpanKindRoot, Status: types.SpanStatusRunning,
						Name: "knowledge_processing",
					})
					rootResult <- err
				}()
			}
			startCleanup := func() {
				workers.Add(1)
				go func() {
					defer workers.Done()
					_, err := r.PrepareReparseCleanup(cleanupCtx, k, 1, strings.Repeat("a", 64))
					cleanupResult <- err
				}()
			}
			defer func() {
				unlock()
				cancelRoot()
				cancelCleanup()
				joined := make(chan struct{})
				go func() { workers.Wait(); close(joined) }()
				select {
				case <-joined:
				case <-time.After(3 * time.Second):
					t.Error("actors did not join before fixture teardown")
				}
			}()
			if ownerActor == "root" {
				startRoot()
			} else {
				startCleanup()
			}
			var owner, waiter int
			select {
			case owner = <-ownerPID:
			case <-time.After(3 * time.Second):
				t.Fatal("owner did not reach held transaction")
			}
			if waiterActor == "root" {
				startRoot()
			} else {
				startCleanup()
			}
			select {
			case waiter = <-waiterPID:
			case <-time.After(3 * time.Second):
				t.Fatal("waiter did not reach real group lock")
			}
			require.Eventually(t, func() bool {
				var blocked bool
				query := `SELECT EXISTS(SELECT 1 FROM pg_locks a JOIN pg_locks b
ON a.locktype=b.locktype AND a.database=b.database AND a.classid=b.classid AND a.objid=b.objid AND a.objsubid=b.objsubid
WHERE a.pid=? AND a.granted AND b.pid=? AND NOT b.granted AND a.locktype='advisory'
AND a.classid::bigint=((hashtextextended(?,0)>>32)&4294967295)
AND a.objid::bigint=(hashtextextended(?,0)&4294967295)
AND ?=ANY(pg_blocking_pids(?)))`
				return db.Raw(query, owner, waiter, "reparse:"+k.KnowledgeBaseID, "reparse:"+
					k.KnowledgeBaseID, owner, waiter).Scan(&blocked).Error == nil && blocked
			}, 3*time.Second, 10*time.Millisecond)
			t.Logf("order=%s owner_pid=%d waiter_pid=%d exact_group_lock_observed=true", order, owner, waiter)
			unlock()
			var rootErr, cleanupErr error
			select {
			case rootErr = <-rootResult:
			case <-time.After(3 * time.Second):
				t.Fatal("root did not finish")
			}
			select {
			case cleanupErr = <-cleanupResult:
			case <-time.After(3 * time.Second):
				t.Fatal("cleanup did not finish")
			}
			if order == "root_first" {
				require.NoError(t, rootErr)
				require.ErrorIs(t, cleanupErr, types.ErrReparseCleanupReview)
			} else {
				require.NoError(t, cleanupErr)
				require.ErrorIs(t, rootErr, types.ErrReparseCleanupReview)
			}
			var doc types.Knowledge
			require.NoError(t, db.First(&doc, "id=?", k.ID).Error)
			require.Equal(t, ReparseCleanupSnapshot(k), ReparseCleanupSnapshot(&doc))
			var tenant types.Tenant
			require.NoError(t, db.First(&tenant, k.TenantID).Error)
			require.EqualValues(t, 100, tenant.StorageUsed)
		})
	}
}

func TestReparseRootPostgresCommitReceipt(t *testing.T) {
	db := reparseCleanupPG(t)
	_, k, ctx := newReparseRaceFixture(t, db)
	pool, err := db.DB()
	require.NoError(t, err)
	armed := &atomic.Bool{}
	armed.Store(true)
	faultDB := db.Session(&gorm.Session{NewDB: true})
	faultDB.Statement = &gorm.Statement{DB: faultDB, Context: ctx, ConnPool: &legacyAckLossPool{DB: pool, armed: armed}}
	request := &types.KnowledgeProcessingSpan{
		KnowledgeID: k.ID, SpanID: uuid.NewString(), Kind: types.SpanKindRoot,
		Status: types.SpanStatusRunning, Name: "knowledge_processing",
	}
	attempt, err := (&knowledgeSpanRepository{db: faultDB}).CreateRootAttempt(ctx, request)
	require.NoError(t, err)
	require.Equal(t, 2, attempt)
	require.False(t, armed.Load(), "real post-COMMIT loss was injected")
	attempt, err = (&knowledgeSpanRepository{db: db}).CreateRootAttempt(ctx, request)
	require.NoError(t, err)
	require.Equal(t, 2, attempt)
	wrong := *request
	wrong.Metadata = types.JSONMap{"different": true}
	_, err = (&knowledgeSpanRepository{db: db}).CreateRootAttempt(ctx, &wrong)
	require.ErrorIs(t, err, types.ErrReparseCleanupReview)
	_, err = (&knowledgeSpanRepository{db: db}).
		CreateRootAttempt(ctx, &types.KnowledgeProcessingSpan{
			KnowledgeID: k.ID, SpanID: uuid.NewString(),
			Kind: types.SpanKindRoot, Status: types.SpanStatusRunning, Name: "knowledge_processing",
		})
	require.ErrorIs(t, err, types.ErrReparseCleanupReview)
	var latestAttempt int
	require.NoError(t, db.Model(&types.KnowledgeProcessingSpan{}).Where("knowledge_id=?", k.ID).Select("MAX(attempt)").
		Scan(&latestAttempt).Error)
	require.Equal(t, 2, latestAttempt)
}
