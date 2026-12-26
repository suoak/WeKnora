package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func failedFixture(t *testing.T, db *gorm.DB) (context.Context, WikiFailedOpSettlement) {
	t.Helper()
	require.NoError(t, InitializeWikiSourceGuardTransactions(db))
	var ctx context.Context
	var id int64
	if db.Name() == "postgres" {
		require.NoError(t, db.Exec(`INSERT INTO knowledges (id,tenant_id,knowledge_base_id,parse_status,pending_subtasks_count) VALUES ('doc-1',1,'kb-1','finalizing',1)`).Error)
		require.NoError(t, db.Exec(`INSERT INTO knowledge_processing_spans (knowledge_id,attempt,span_id,name,kind,status) VALUES ('doc-1',1,'root-1','parse','root','running')`).Error)
		stamp := time.Now().UTC().Truncate(time.Microsecond)
		op := makePendingOp(types.TypeWikiIngest, types.TaskScopeKnowledgeBase, "kb-1", "ingest", "doc-1", []byte(`{"knowledge_id":"doc-1","attempt":1}`))
		op.ClaimedAt = &stamp
		require.NoError(t, db.Create(op).Error)
		id = op.ID
		require.NoError(t, db.Create(&types.TaskPendingOp{TenantID: 1, TaskType: WikiConflictRetryTaskType, Scope: WikiConflictRetryScope, ScopeID: "kb-1", Op: "retry", DedupKey: wikiConflictDedupKey(id), Payload: []byte(`{}`)}).Error)
		ctx = types.WithWikiClaimOwner(context.Background(), 1, "kb-1", map[int64]time.Time{id: stamp})
	} else {
		require.NoError(t, db.AutoMigrate(&types.TaskDeadLetter{}))
		ctx, id = settlementFixture(t, db)
	}
	require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=?", id).UpdateColumn("fail_count", 5).Error)
	return ctx, WikiFailedOpSettlement{TenantID: 1, KBID: "kb-1", OpID: id, KnowledgeID: "doc-1", Op: "ingest", Attempt: 1,
		ReleaseSlot: true, RequireClaim: true, RetryLimit: 5, Archive: &types.TaskDeadLetter{RelatedID: "doc-1", Payload: []byte(`{"knowledge_id":"doc-1","attempt":1}`)}}
}

func runFailed(db *gorm.DB, ctx context.Context, req WikiFailedOpSettlement) error {
	handled, err := RequeueFailedWikiPendingOp(ctx, NewTaskPendingOpsRepository(db), NewTaskDeadLetterRepository(db), &knowledgeRepository{db: db}, req)
	if !handled {
		return errors.New("native request was not handled")
	}
	return err
}

func assertFailedRows(t *testing.T, db *gorm.DB, req WikiFailedOpSettlement, pending, sidecars, letters int64) {
	t.Helper()
	var count int64
	require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=?", req.OpID).Count(&count).Error)
	require.Equal(t, pending, count)
	require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("dedup_key=? AND task_type=?", wikiConflictDedupKey(req.OpID), WikiConflictRetryTaskType).Count(&count).Error)
	require.Equal(t, sidecars, count)
	require.NoError(t, db.Model(&types.TaskDeadLetter{}).Count(&count).Error)
	require.Equal(t, letters, count)
}

func failedRollbackMatrix(t *testing.T, open func(*testing.T) *gorm.DB) {
	for _, point := range []string{"lock", "decrement", "promote", "op_delete", "sidecar_delete"} {
		t.Run(point, func(t *testing.T) {
			db := open(t)
			ctx, req := failedFixture(t, db)
			injected := errors.New("injected " + point)
			hit, insertObserved := false, false
			require.NoError(t, db.Callback().Create().After("gorm:create").Register("failed:observe", func(tx *gorm.DB) {
				if tx.Statement.Table == "task_dead_letters" && tx.Error == nil {
					insertObserved = true
				}
			}))
			require.NoError(t, db.Callback().Update().Before("gorm:update").Register("failed:update", func(tx *gorm.DB) {
				if tx.Statement.Table != "knowledges" {
					return
				}
				dest, ok := tx.Statement.Dest.(map[string]interface{})
				if !ok {
					return
				}
				expr, isExpr := dest["pending_subtasks_count"].(clause.Expr)
				match := point == "lock" && isExpr && expr.SQL == "pending_subtasks_count" || point == "decrement" && isExpr && expr.SQL == "pending_subtasks_count - 1" || point == "promote" && dest["parse_status"] == types.ParseStatusCompleted
				if match {
					hit = true
					tx.AddError(injected)
				}
			}))
			deletes := 0
			require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register("failed:delete", func(tx *gorm.DB) {
				if tx.Statement.Table != "task_pending_ops" {
					return
				}
				deletes++
				if point == "op_delete" && deletes == 1 || point == "sidecar_delete" && deletes == 2 {
					hit = true
					tx.AddError(injected)
				}
			}))
			require.ErrorIs(t, runFailed(db, ctx, req), injected)
			require.True(t, hit, point)
			require.True(t, insertObserved, "must observe archive before fault")
			assertFailedRows(t, db, req, 1, 1, 0)
			assertSettlementKnowledge(t, db, 1, "finalizing")
			var row types.TaskPendingOp
			require.NoError(t, db.First(&row, req.OpID).Error)
			require.Equal(t, 5, row.FailCount)
			require.NotNil(t, row.ClaimedAt)
			require.NoError(t, db.Callback().Update().Remove("failed:update"))
			require.NoError(t, db.Callback().Delete().Remove("failed:delete"))
			require.NoError(t, db.Callback().Create().Remove("failed:observe"))
			// New repository objects emulate a restarted service over the durable rows.
			require.NoError(t, runFailed(db, ctx, req))
			assertFailedRows(t, db, req, 0, 0, 1)
			assertSettlementKnowledge(t, db, 0, "completed")
			require.ErrorIs(t, runFailed(db, ctx, req), types.ErrWikiClaimChanged)
			assertFailedRows(t, db, req, 0, 0, 1)
			var dl types.TaskDeadLetter
			require.NoError(t, db.First(&dl).Error)
			require.Equal(t, 6, dl.FailCount)
			require.False(t, dl.FailedAt.IsZero())
		})
	}
}

func TestFailedWikiSettlementRollbackSQLite(t *testing.T) {
	failedRollbackMatrix(t, setupTaskQueueTestDB)
}

func failedCountsAndSidecars(t *testing.T, open func(*testing.T) *gorm.DB) {
	for _, scenario := range []string{"one", "two", "retract", "refresh", "attempt_zero", "old_attempt"} {
		t.Run(scenario, func(t *testing.T) {
			db := open(t)
			ctx, req := failedFixture(t, db)
			sibling := types.TaskPendingOp{TenantID: 1, TaskType: WikiConflictRetryTaskType, Scope: WikiConflictRetryScope, ScopeID: "kb-1", Op: "retry", DedupKey: wikiConflictDedupKey(req.OpID + 999), Payload: []byte(`{}`)}
			require.NoError(t, db.Create(&sibling).Error)
			want, status := 0, "completed"
			switch scenario {
			case "two":
				require.NoError(t, db.Exec("UPDATE knowledges SET pending_subtasks_count=2 WHERE id='doc-1'").Error)
				want, status = 1, "finalizing"
			case "retract":
				req.Op = "retract"
				req.ReleaseSlot = false
				require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=?", req.OpID).UpdateColumn("op", "retract").Error)
				want, status = 1, "finalizing"
			case "refresh":
				req.ReleaseSlot = false
				want, status = 1, "finalizing"
			case "attempt_zero":
				req.Attempt = 0
				require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=?", req.OpID).UpdateColumn("payload", []byte(`{"knowledge_id":"doc-1"}`)).Error)
			case "old_attempt":
				if db.Name() == "postgres" {
					require.NoError(t, db.Exec("INSERT INTO knowledge_processing_spans (knowledge_id,attempt,span_id,name,kind,status) VALUES ('doc-1',2,'root-2','parse','root','running')").Error)
				} else {
					require.NoError(t, db.Exec("INSERT INTO knowledge_processing_spans (knowledge_id,attempt) VALUES ('doc-1',2)").Error)
				}
				want, status = 1, "finalizing"
			}
			require.NoError(t, runFailed(db, ctx, req))
			assertFailedRows(t, db, req, 0, 0, 1)
			assertSettlementKnowledge(t, db, want, status)
			var n int64
			require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=?", sibling.ID).Count(&n).Error)
			require.EqualValues(t, 1, n)
		})
	}
}

func TestFailedWikiSettlementCountsAndSidecars(t *testing.T) {
	failedCountsAndSidecars(t, setupTaskQueueTestDB)
}

func failedClaimsAndIdentity(t *testing.T, open func(*testing.T) *gorm.DB) {
	for _, scenario := range []string{"no_owner", "unowned_active", "stale", "missing_stamp", "tenant", "kb", "missing_row", "empty_key", "wrong_key", "wrong_payload", "bad_json", "wrong_op", "wrong_attempt"} {
		t.Run(scenario, func(t *testing.T) {
			db := open(t)
			ctx, req := failedFixture(t, db)
			poison := false
			if scenario == "bad_json" && db.Name() == "postgres" {
				t.Skip("real JSONB migration rejects malformed JSON before it can become a queue row")
			}
			switch scenario {
			case "no_owner":
				ctx = context.Background()
			case "unowned_active":
				ctx = context.Background()
				req.RequireClaim = false
			case "stale":
				ctx = types.WithWikiClaimOwner(context.Background(), 1, "kb-1", map[int64]time.Time{req.OpID: time.Unix(1, 0)})
			case "missing_stamp":
				ctx = types.WithWikiClaimOwner(context.Background(), 1, "kb-1", map[int64]time.Time{})
			case "tenant":
				req.TenantID = 2
			case "kb":
				req.KBID = "other"
			case "missing_row":
				req.OpID += 999
			default:
				poison = true
				column, value := "dedup_key", interface{}("")
				switch scenario {
				case "wrong_key":
					value = "other"
				case "wrong_payload":
					column, value = "payload", []byte(`{"knowledge_id":"other","attempt":1,"private":"never-copy"}`)
				case "bad_json":
					column, value = "payload", []byte(`never-copy`)
				case "wrong_op":
					column, value = "op", "bogus"
				case "wrong_attempt":
					column, value = "payload", []byte(`{"knowledge_id":"doc-1","attempt":2}`)
				}
				require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=?", req.OpID).UpdateColumn(column, value).Error)
			}
			guardCalled := false
			req.SourceGuard = func(context.Context) error { guardCalled = true; return nil }
			err := runFailed(db, ctx, req)
			if !poison {
				require.ErrorIs(t, err, types.ErrWikiClaimChanged)
				require.False(t, guardCalled)
				var n int64
				require.NoError(t, db.Model(&types.TaskDeadLetter{}).Count(&n).Error)
				require.Zero(t, n)
				return
			}
			require.NoError(t, err)
			require.False(t, guardCalled)
			assertFailedRows(t, db, req, 0, 0, 1)
			assertSettlementKnowledge(t, db, 1, "finalizing")
			var dl types.TaskDeadLetter
			require.NoError(t, db.First(&dl).Error)
			require.Empty(t, dl.RelatedID)
			require.True(t, failedIdentityProjection(dl.Payload))
			require.NotContains(t, string(dl.Payload), "never-copy")
			require.ErrorIs(t, runFailed(db, ctx, req), types.ErrWikiClaimChanged)
			assertFailedRows(t, db, req, 0, 0, 1)
		})
	}
}

// failedIdentityProjection checks the durable JSON projection independently of layout.
func failedIdentityProjection(payload []byte) bool {
	var projection map[string]json.RawMessage
	if json.Unmarshal(payload, &projection) != nil {
		return false
	}
	value, found := projection["invalid_identity"]
	var invalid bool
	return found && json.Unmarshal(value, &invalid) == nil && invalid
}

func TestFailedWikiSettlementClaimsAndIdentity(t *testing.T) {
	failedClaimsAndIdentity(t, setupTaskQueueTestDB)
	t.Run("json_projection", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			payload string
			want    bool
		}{
			{"compact", `{"invalid_identity":true}`, true},
			{"spaced", `{"payload_bytes": 42, "invalid_identity": true}`, true},
			{"missing", `{}`, false},
			{"false", `{"invalid_identity":false}`, false},
			{"string", `{"invalid_identity":"true"}`, false},
			{"invalid", `not-json`, false},
			{"null", `{"invalid_identity":null}`, false},
			{"number", `{"invalid_identity":1}`, false},
			{"uppercase", `{"INVALID_IDENTITY":true}`, false},
			{"mixed_case", `{"Invalid_Identity":true}`, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				require.Equal(t, tc.want, failedIdentityProjection([]byte(tc.payload)))
			})
		}
	})
}

func failedTypedNilAndSameDB(t *testing.T, open func(*testing.T) *gorm.DB) {
	db := open(t)
	ctx, req := failedFixture(t, db)
	var nilDL *taskDeadLetterRepository
	var nilPending *taskPendingOpsRepository
	var nilKnowledge *knowledgeRepository
	other := open(t)
	cases := []struct {
		p *taskPendingOpsRepository
		a *taskDeadLetterRepository
		k *knowledgeRepository
	}{
		{NewTaskPendingOpsRepository(db).(*taskPendingOpsRepository), nilDL, &knowledgeRepository{db: db}},
		{nilPending, NewTaskDeadLetterRepository(db).(*taskDeadLetterRepository), &knowledgeRepository{db: db}},
		{NewTaskPendingOpsRepository(db).(*taskPendingOpsRepository), NewTaskDeadLetterRepository(db).(*taskDeadLetterRepository), nilKnowledge},
		{NewTaskPendingOpsRepository(db).(*taskPendingOpsRepository), NewTaskDeadLetterRepository(other).(*taskDeadLetterRepository), &knowledgeRepository{db: db}},
		{NewTaskPendingOpsRepository(db).(*taskPendingOpsRepository), NewTaskDeadLetterRepository(db).(*taskDeadLetterRepository), &knowledgeRepository{db: other}},
	}
	for i, c := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			handled, err := RequeueFailedWikiPendingOp(ctx, c.p, c.a, c.k, req)
			require.True(t, handled)
			require.ErrorIs(t, err, ErrWikiCheckpointUnavailable)
			assertFailedRows(t, db, req, 1, 1, 0)
		})
	}
}

func TestFailedWikiSettlementTypedNilAndSameDB(t *testing.T) {
	failedTypedNilAndSameDB(t, setupTaskQueueTestDB)
}

func failedBudgetAndSourceGuardRollback(t *testing.T, open func(*testing.T) *gorm.DB) {
	db := open(t)
	ctx, req := failedFixture(t, db)
	denied := errors.New("source denied")
	req.SourceGuard = func(context.Context) error { return denied }
	require.ErrorIs(t, runFailed(db, ctx, req), denied)
	var row types.TaskPendingOp
	require.NoError(t, db.First(&row, req.OpID).Error)
	require.Equal(t, 5, row.FailCount)
	assertFailedRows(t, db, req, 1, 1, 0)
	req.SourceGuard = nil
	require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=?", req.OpID).UpdateColumn("fail_count", 4).Error)
	require.NoError(t, runFailed(db, ctx, req))
	// A fresh scan destination must observe SQL NULL rather than retain a
	// pointer populated by the earlier claim read.
	row = types.TaskPendingOp{}
	require.NoError(t, db.First(&row, req.OpID).Error)
	require.Equal(t, 5, row.FailCount)
	require.Nil(t, row.ClaimedAt)
	// A stale owner cannot spend a second retry after the successful release.
	require.ErrorIs(t, runFailed(db, ctx, req), types.ErrWikiClaimChanged)
	req.RequireClaim = false
	require.NoError(t, runFailed(db, context.Background(), req))
	assertFailedRows(t, db, req, 0, 0, 1)
	var dl types.TaskDeadLetter
	require.NoError(t, db.First(&dl).Error)
	require.False(t, strings.Contains(dl.LastError, "source denied"))
}

func TestFailedWikiSettlementBudgetAndSourceGuardRollback(t *testing.T) {
	failedBudgetAndSourceGuardRollback(t, setupTaskQueueTestDB)
}

type failedOpaquePending struct {
	interfaces.TaskPendingOpsRepository
}
type failedOpaqueArchive struct {
	interfaces.TaskDeadLetterRepository
}
type failedOpaqueKnowledge struct{ interfaces.KnowledgeRepository }

func TestFailedWikiSettlementMixedAdaptersAndStoredRefresh(t *testing.T) {
	db := setupTaskQueueTestDB(t)
	ctx, req := failedFixture(t, db)
	p, a, k := NewTaskPendingOpsRepository(db), NewTaskDeadLetterRepository(db), &knowledgeRepository{db: db}
	for _, tc := range []struct {
		name string
		p    interfaces.TaskPendingOpsRepository
		a    interfaces.TaskDeadLetterRepository
		k    interfaces.KnowledgeRepository
	}{
		{"opaque_archive", p, failedOpaqueArchive{a}, k},
		{"opaque_pending", failedOpaquePending{p}, a, k},
		{"opaque_knowledge", p, a, failedOpaqueKnowledge{k}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handled, err := RequeueFailedWikiPendingOp(ctx, tc.p, tc.a, tc.k, req)
			require.True(t, handled)
			require.ErrorIs(t, err, ErrWikiCheckpointUnavailable)
			assertFailedRows(t, db, req, 1, 1, 0)
		})
	}
	require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=?", req.OpID).UpdateColumn("payload", []byte(`{"knowledge_id":"doc-1","attempt":1,"derived_refresh_only":true}`)).Error)
	// Direct callers cannot override the durable refresh flag with ReleaseSlot.
	require.True(t, req.ReleaseSlot)
	require.NoError(t, runFailed(db, ctx, req))
	assertSettlementKnowledge(t, db, 1, "finalizing")
	assertFailedRows(t, db, req, 0, 0, 1)
}
