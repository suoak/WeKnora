package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type reparseSQLStateError string

func (e reparseSQLStateError) Error() string    { return "synthetic postgres state" }
func (e reparseSQLStateError) SQLState() string { return string(e) }

func TestReparseLockTimeoutClassification(t *testing.T) {
	require.True(t, isReparseLockTimeout(reparseSQLStateError("55P03")))
	require.True(t, isReparseLockTimeout(errors.Join(errors.New("outer"), reparseSQLStateError("55P03"))))
	require.False(t, isReparseLockTimeout(reparseSQLStateError("57014")))
	require.False(t, isReparseLockTimeout(context.DeadlineExceeded))
}

func newReparseFailedSQLiteFixture(t *testing.T) (*knowledgeRepository, *types.Knowledge, context.Context, *gorm.DB) {
	t.Helper()
	_, db := setupSpanTestRepo(t)
	require.NoError(t, db.AutoMigrate(&types.Tenant{}, &types.KnowledgeBase{}, &types.Knowledge{},
		&types.TaskPendingOp{}, &types.User{}, &types.TenantMember{}, &types.KnowledgeReparseCleanup{}))
	tenant := types.Tenant{ID: 7, Name: "synthetic", StorageUsed: 100, Status: "active"}
	require.NoError(t, db.Create(&tenant).Error)
	kb := types.KnowledgeBase{ID: uuid.NewString(), TenantID: tenant.ID, Name: "synthetic", Type: "document"}
	require.NoError(t, db.Create(&kb).Error)
	user := types.User{ID: uuid.NewString(), Username: uuid.NewString(), Email: uuid.NewString() +
		"@synthetic.invalid", PasswordHash: "synthetic-unused", IsActive: true, TenantID: tenant.ID}
	require.NoError(t, db.Create(&user).Error)
	require.NoError(t, db.Create(&types.TenantMember{
		UserID: user.ID, TenantID: tenant.ID,
		Role: types.TenantRoleContributor, Status: types.TenantMemberStatusActive,
	}).Error)
	k := types.Knowledge{
		ID: uuid.NewString(), TenantID: tenant.ID, KnowledgeBaseID: kb.ID, Type: "file", Channel: "web",
		FileName: "source.txt", FileType: "txt", FilePath: "synthetic-source", FileSize: 10,
		FileHash: strings.Repeat("a", 32), StorageSize: 20, ParseStatus: types.ParseStatusFinalizing,
		EnableStatus: "enabled", PendingSubtasksCount: 1, EmbeddingModelID: "synthetic",
	}
	require.NoError(t, db.Create(&k).Error)
	ctx := context.WithValue(context.Background(), types.UserIDContextKey, user.ID)
	ctx = types.WithCaller(ctx, types.Caller{UserID: user.ID, TenantID: tenant.ID, Role: types.TenantRoleContributor})
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: user.ID})
	ctx, err := access.WithKBTaskWrite(ctx, &kb, tenant.ID)
	require.NoError(t, err)
	return &knowledgeRepository{db: db}, &k, ctx, db
}

func addReparseSpan(t *testing.T, db *gorm.DB, kid string, kind, status, parent string) {
	t.Helper()
	require.NoError(t, db.Create(&types.KnowledgeProcessingSpan{
		KnowledgeID: kid, Attempt: 1, SpanID: uuid.NewString(), ParentSpanID: parent,
		Kind: kind, Name: kind + "-" + status, Status: status,
	}).Error)
}

func addFailedGenerationShape(t *testing.T, db *gorm.DB, kid, rootID string) {
	t.Helper()
	for _, status := range []string{
		types.SpanStatusDone, types.SpanStatusDone, types.SpanStatusDone,
		types.SpanStatusDone, types.SpanStatusSkipped,
	} {
		addReparseSpan(t, db, kid, types.SpanKindStage, status, rootID)
	}
	for _, status := range []string{
		types.SpanStatusDone, types.SpanStatusDone, types.SpanStatusDone,
		types.SpanStatusFailed, types.SpanStatusFailed, types.SpanStatusCancelled, types.SpanStatusCancelled,
	} {
		addReparseSpan(t, db, kid, types.SpanKindSubSpan, status, rootID)
	}
}

func createOriginalReparseOp(
	t *testing.T, db *gorm.DB, k *types.Knowledge, payload string, failCount int,
) types.TaskPendingOp {
	t.Helper()
	op := types.TaskPendingOp{
		TenantID: k.TenantID, TaskType: types.TypeWikiIngest, Scope: types.TaskScopeKnowledgeBase,
		ScopeID: k.KnowledgeBaseID, DedupKey: k.ID, Op: "ingest",
		Payload: json.RawMessage(payload), FailCount: failCount,
		EnqueuedAt: time.Now().UTC().Truncate(time.Microsecond),
	}
	require.NoError(t, db.Create(&op).Error)
	require.NoError(t, db.First(&op, op.ID).Error)
	return op
}

func TestReparseFailedGenerationAdmissionSQLite(t *testing.T) {
	t.Run("doc1_failed_cancelled_fail1_preserves_original_and_settles_once", func(t *testing.T) {
		r, k, ctx, db := newReparseFailedSQLiteFixture(t)
		rootID := uuid.NewString()
		require.NoError(t, db.Create(&types.KnowledgeProcessingSpan{
			KnowledgeID: k.ID, Attempt: 1, SpanID: rootID, Kind: types.SpanKindRoot,
			Name: "knowledge_processing", Status: types.SpanStatusDone,
		}).Error)
		addFailedGenerationShape(t, db, k.ID, rootID)
		original := createOriginalReparseOp(t, db, k,
			fmt.Sprintf(`{"op":"ingest","knowledge_id":%q,"attempt":1,"language":"zh-CN"}`, k.ID), 1)
		before, err := r.PrepareReparseCleanup(ctx, k, 1, strings.Repeat("a", 64))
		require.NoError(t, err)
		require.NotNil(t, before)
		require.Equal(t, "prepared", before.State)
		require.Equal(t, 1, before.Attempt)
		var retained []types.ReparseOriginalOp
		require.NoError(t, json.Unmarshal(before.OriginalOps, &retained))
		require.Len(t, retained, 1)
		require.Equal(t, original.ID, retained[0].Row.ID)
		require.Equal(t, original.TenantID, retained[0].Row.TenantID)
		require.Equal(t, original.TaskType, retained[0].Row.TaskType)
		require.Equal(t, original.Scope, retained[0].Row.Scope)
		require.Equal(t, original.ScopeID, retained[0].Row.ScopeID)
		require.Equal(t, original.DedupKey, retained[0].Row.DedupKey)
		require.Equal(t, original.Op, retained[0].Row.Op)
		require.Equal(t, 1, retained[0].Row.FailCount)
		require.Equal(t, original.EnqueuedAt, retained[0].Row.EnqueuedAt)
		require.Nil(t, retained[0].Row.ClaimedAt)
		require.Equal(t, []byte(original.Payload), retained[0].PayloadBytes)
		var remainingOps, remainingSpans, receipts int64
		require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("scope_id=?", k.KnowledgeBaseID).
			Count(&remainingOps).Error)
		require.Zero(t, remainingOps)
		require.NoError(t, db.Model(&types.KnowledgeProcessingSpan{}).Where("knowledge_id=?", k.ID).
			Where("status IN ?", []string{types.SpanStatusFailed, types.SpanStatusCancelled}).
			Count(&remainingSpans).Error)
		require.EqualValues(t, 4, remainingSpans)
		require.NoError(t, db.Model(&types.KnowledgeReparseCleanup{}).Where("knowledge_id=?", k.ID).
			Count(&receipts).Error)
		require.EqualValues(t, 1, receipts)
		var afterDoc types.Knowledge
		require.NoError(t, db.First(&afterDoc, "id=?", k.ID).Error)
		require.Equal(t, ReparseCleanupSnapshot(k), ReparseCleanupSnapshot(&afterDoc))
		var account types.Tenant
		require.NoError(t, db.First(&account, k.TenantID).Error)
		require.EqualValues(t, 100, account.StorageUsed)
		// Reusing the same request receipt cannot create a second preparation.
		_, err = r.PrepareReparseCleanup(ctx, k, 1, strings.Repeat("a", 64))
		require.ErrorIs(t, err, types.ErrReparseCleanupReview)
		// Follow the existing prepared -> external_started -> external_done -> accounted path.
		require.NoError(t, r.TransitionReparseCleanup(ctx, before, "prepared", "external_started"))
		require.NoError(t, r.TransitionReparseCleanup(ctx, before, "external_started", "external_done"))
		require.NoError(t, r.SettleReparseCleanup(ctx, before, k))
		require.NoError(t, r.SettleReparseCleanup(ctx, before, k))
		require.NoError(t, db.First(&afterDoc, "id=?", k.ID).Error)
		require.Zero(t, afterDoc.StorageSize)
		require.NoError(t, db.First(&account, k.TenantID).Error)
		require.EqualValues(t, 80, account.StorageUsed)
	})

	t.Run("doc3_other_kind_failed_fail0_and_source_sidecar_still_rejected", func(t *testing.T) {
		r, k, ctx, db := newReparseFailedSQLiteFixture(t)
		rootID := uuid.NewString()
		require.NoError(t, db.Create(&types.KnowledgeProcessingSpan{
			KnowledgeID: k.ID, Attempt: 1, SpanID: rootID, Kind: types.SpanKindRoot,
			Name: "knowledge_processing", Status: types.SpanStatusDone,
		}).Error)
		addReparseSpan(t, db, k.ID, types.SpanKindSubSpan, types.SpanStatusFailed, rootID)
		original := createOriginalReparseOp(t, db, k,
			fmt.Sprintf(`{"op":"ingest","knowledge_id":%q,"attempt":1,"language":"zh-CN"}`, k.ID), 0)
		run, err := r.PrepareReparseCleanup(ctx, k, 1, strings.Repeat("a", 64))
		require.NoError(t, err)
		require.NotNil(t, run)
		require.Equal(t, "prepared", run.State)
		_ = k
		// A fresh fixture with the source block sidecar must still fail closed.
		r2, k2, ctx2, db2 := newReparseFailedSQLiteFixture(t)
		root2 := uuid.NewString()
		require.NoError(t, db2.Create(&types.KnowledgeProcessingSpan{
			KnowledgeID: k2.ID, Attempt: 1, SpanID: root2, Kind: types.SpanKindRoot,
			Name: "knowledge_processing", Status: types.SpanStatusDone,
		}).Error)
		addReparseSpan(t, db2, k2.ID, types.SpanKindSubSpan, types.SpanStatusFailed, root2)
		original2 := createOriginalReparseOp(t, db2, k2,
			fmt.Sprintf(`{"op":"ingest","knowledge_id":%q,"attempt":1,"language":"zh-CN"}`, k2.ID), 0)
		require.NoError(t, db2.Create(&types.TaskPendingOp{
			TenantID: k2.TenantID, TaskType: "wiki:state", Scope: wikiStateScope, ScopeID: k2.KnowledgeBaseID,
			DedupKey: k2.KnowledgeBaseID, Op: "blocked",
			Payload: json.RawMessage(`{"reason":"source_verification_required"}`),
		}).Error)
		_, err = r2.PrepareReparseCleanup(ctx2, k2, 1, strings.Repeat("a", 64))
		require.ErrorIs(t, err, types.ErrReparseCleanupReview)
		var kept types.TaskPendingOp
		require.NoError(t, db2.First(&kept, original2.ID).Error)
		require.Equal(t, original2.FailCount, kept.FailCount)
		require.Equal(t, original2.Payload, kept.Payload)
		require.Equal(t, 0, original2.FailCount)
		var block types.TaskPendingOp
		require.NoError(t, db2.Where("task_type=? AND scope=?", "wiki:state", wikiStateScope).Take(&block).Error)
		require.Equal(t, "blocked", block.Op)
		var receipts int64
		require.NoError(t, db2.Model(&types.KnowledgeReparseCleanup{}).Where("knowledge_id=?", k2.ID).
			Count(&receipts).Error)
		require.Zero(t, receipts)
		var retained []types.ReparseOriginalOp
		require.NoError(t, json.Unmarshal(run.OriginalOps, &retained))
		require.Len(t, retained, 1)
		require.Equal(t, original.ID, retained[0].Row.ID)
		require.Equal(t, 0, retained[0].Row.FailCount)
	})

	for _, test := range []struct {
		name    string
		fail    int
		payload func(string) string
		claimed bool
		badSpan string
		wantErr error
	}{
		{name: "fail_budget_five_allowed", fail: types.WikiMaxFailRetries},
		{name: "fail_budget_six_rejected", fail: types.WikiMaxFailRetries + 1, wantErr: types.ErrReparseCleanupReview},
		{name: "negative_fail_rejected", fail: -1, wantErr: types.ErrReparseCleanupReview},
		{
			name: "derived_refresh_rejected", fail: 1, wantErr: types.ErrReparseCleanupReview,
			payload: func(id string) string {
				return fmt.Sprintf(`{"op":"ingest","knowledge_id":%q,"attempt":1,"derived_refresh_only":true}`, id)
			},
		},
		{
			name: "retract_field_rejected", fail: 1, wantErr: types.ErrReparseCleanupReview,
			payload: func(id string) string {
				return fmt.Sprintf(`{"op":"ingest","knowledge_id":%q,"attempt":1,"doc_title":"private"}`, id)
			},
		},
		{
			name: "alias_key_rejected", fail: 1, wantErr: types.ErrReparseCleanupReview,
			payload: func(id string) string {
				return fmt.Sprintf(`{"op":"ingest","Knowledge_ID":%q,"attempt":1}`, id)
			},
		},
		{
			name: "duplicate_key_rejected", fail: 1, wantErr: types.ErrReparseCleanupReview,
			payload: func(id string) string {
				return fmt.Sprintf(`{"op":"ingest","knowledge_id":"other","knowledge_id":%q,"attempt":1}`, id)
			},
		},
		{name: "claimed_rejected", fail: 1, claimed: true, wantErr: types.ErrReparseCleanupReview},
		{name: "unknown_span_rejected", fail: 1, badSpan: "private-unknown", wantErr: types.ErrReparseCleanupReview},
		{
			name: "running_span_rejected", fail: 1, badSpan: types.SpanStatusRunning,
			wantErr: types.ErrReparseCleanupReview,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			r, k, ctx, db := newReparseFailedSQLiteFixture(t)
			rootID := uuid.NewString()
			require.NoError(t, db.Create(&types.KnowledgeProcessingSpan{
				KnowledgeID: k.ID, Attempt: 1, SpanID: rootID, Kind: types.SpanKindRoot,
				Name: "knowledge_processing", Status: types.SpanStatusDone,
			}).Error)
			if test.badSpan != "" {
				addReparseSpan(t, db, k.ID, types.SpanKindStage, test.badSpan, rootID)
			} else {
				addReparseSpan(t, db, k.ID, types.SpanKindSubSpan, types.SpanStatusFailed, rootID)
			}
			payload := fmt.Sprintf(`{"op":"ingest","knowledge_id":%q,"attempt":1,"language":"zh-CN"}`, k.ID)
			if test.payload != nil {
				payload = test.payload(k.ID)
			}
			original := createOriginalReparseOp(t, db, k, payload, test.fail)
			if test.claimed {
				now := time.Now().UTC()
				require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=?", original.ID).
					Update("claimed_at", now).Error)
				original.ClaimedAt = &now
			}
			run, err := r.PrepareReparseCleanup(ctx, k, 1, strings.Repeat("a", 64))
			if test.wantErr != nil {
				require.ErrorIs(t, err, test.wantErr)
				var kept types.TaskPendingOp
				require.NoError(t, db.First(&kept, original.ID).Error)
				require.Equal(t, original.FailCount, kept.FailCount)
				require.Equal(t, original.Payload, kept.Payload)
				if test.claimed {
					require.NotNil(t, kept.ClaimedAt)
				}
				var receipts int64
				require.NoError(t, db.Model(&types.KnowledgeReparseCleanup{}).Where("knowledge_id=?", k.ID).
					Count(&receipts).Error)
				require.Zero(t, receipts)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, run)
			require.Equal(t, "prepared", run.State)
		})
	}

	for _, test := range []struct {
		name   string
		mutate func(*testing.T, *gorm.DB, *types.Knowledge, types.TaskPendingOp)
	}{
		{name: "source_changed", mutate: func(t *testing.T, db *gorm.DB, k *types.Knowledge, _ types.TaskPendingOp) {
			require.NoError(t, db.Model(&types.Knowledge{}).Where("id=?", k.ID).
				Update("file_hash", strings.Repeat("b", 32)).Error)
		}},
		{name: "new_generation_present", mutate: func(
			t *testing.T, db *gorm.DB, k *types.Knowledge, _ types.TaskPendingOp,
		) {
			require.NoError(t, db.Create(&types.KnowledgeProcessingSpan{
				KnowledgeID: k.ID, Attempt: 2, SpanID: uuid.NewString(), Kind: types.SpanKindRoot,
				Name: "knowledge_processing", Status: types.SpanStatusRunning,
			}).Error)
		}},
		{name: "duplicate_original", mutate: func(
			t *testing.T, db *gorm.DB, _ *types.Knowledge, op types.TaskPendingOp,
		) {
			dup := op
			dup.ID = 0
			require.NoError(t, db.Create(&dup).Error)
		}},
		{name: "pending_mismatch", mutate: func(t *testing.T, db *gorm.DB, k *types.Knowledge, _ types.TaskPendingOp) {
			require.NoError(t, db.Model(&types.Knowledge{}).Where("id=?", k.ID).
				Update("pending_subtasks_count", 2).Error)
		}},
		{name: "wrong_attempt_payload", mutate: func(
			t *testing.T, db *gorm.DB, k *types.Knowledge, op types.TaskPendingOp,
		) {
			p := fmt.Sprintf(`{"op":"ingest","knowledge_id":%q,"attempt":2}`, k.ID)
			require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=?", op.ID).
				Update("payload", json.RawMessage(p)).Error)
		}},
		{name: "wrong_op_payload", mutate: func(t *testing.T, db *gorm.DB, k *types.Knowledge, op types.TaskPendingOp) {
			p := fmt.Sprintf(`{"op":"retract","knowledge_id":%q,"attempt":1}`, k.ID)
			require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=?", op.ID).
				Update("payload", json.RawMessage(p)).Error)
		}},
		{name: "claimed_by_other_worker", mutate: func(
			t *testing.T, db *gorm.DB, _ *types.Knowledge, op types.TaskPendingOp,
		) {
			now := time.Now().UTC()
			require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=?", op.ID).
				Update("claimed_at", now).Error)
		}},
	} {
		t.Run("reject_"+test.name, func(t *testing.T) {
			r, k, ctx, db := newReparseFailedSQLiteFixture(t)
			rootID := uuid.NewString()
			require.NoError(t, db.Create(&types.KnowledgeProcessingSpan{
				KnowledgeID: k.ID, Attempt: 1, SpanID: rootID, Kind: types.SpanKindRoot,
				Name: "knowledge_processing", Status: types.SpanStatusDone,
			}).Error)
			addReparseSpan(t, db, k.ID, types.SpanKindSubSpan, types.SpanStatusFailed, rootID)
			original := createOriginalReparseOp(t, db, k,
				fmt.Sprintf(`{"op":"ingest","knowledge_id":%q,"attempt":1,"language":"zh-CN"}`, k.ID), 1)
			test.mutate(t, db, k, original)
			_, err := r.PrepareReparseCleanup(ctx, k, 1, strings.Repeat("a", 64))
			require.ErrorIs(t, err, types.ErrReparseCleanupReview)
			var receipts int64
			require.NoError(t, db.Model(&types.KnowledgeReparseCleanup{}).Where("knowledge_id=?", k.ID).
				Count(&receipts).Error)
			require.Zero(t, receipts)
			var kept []types.TaskPendingOp
			require.NoError(t, db.Where("scope_id=? AND dedup_key=?", k.KnowledgeBaseID, k.ID).
				Order("id").Find(&kept).Error)
			require.NotEmpty(t, kept)
			for _, row := range kept {
				require.Equal(t, 1, row.FailCount)
			}
		})
	}

	t.Run("delete_failure_rolls_back_failed_generation", func(t *testing.T) {
		r, k, ctx, db := newReparseFailedSQLiteFixture(t)
		rootID := uuid.NewString()
		require.NoError(t, db.Create(&types.KnowledgeProcessingSpan{
			KnowledgeID: k.ID, Attempt: 1, SpanID: rootID, Kind: types.SpanKindRoot,
			Name: "knowledge_processing", Status: types.SpanStatusDone,
		}).Error)
		addReparseSpan(t, db, k.ID, types.SpanKindStage, types.SpanStatusFailed, rootID)
		original := createOriginalReparseOp(t, db, k,
			fmt.Sprintf(`{"op":"ingest","knowledge_id":%q,"attempt":1,"language":"zh-CN"}`, k.ID), 1)
		require.NoError(t, db.Exec(fmt.Sprintf(
			"CREATE TRIGGER reparse_refuse_delete BEFORE DELETE ON task_pending_ops WHEN OLD.id = %d "+
				"BEGIN SELECT RAISE(ABORT, 'synthetic failed-generation delete refusal'); END", original.ID)).Error)
		_, err := r.PrepareReparseCleanup(ctx, k, 1, strings.Repeat("a", 64))
		require.ErrorContains(t, err, "synthetic failed-generation delete refusal")
		var kept types.TaskPendingOp
		require.NoError(t, db.First(&kept, original.ID).Error)
		require.Equal(t, original.FailCount, kept.FailCount)
		require.Equal(t, original.Payload, kept.Payload)
		var receipts int64
		require.NoError(t, db.Model(&types.KnowledgeReparseCleanup{}).Where("knowledge_id=?", k.ID).
			Count(&receipts).Error)
		require.Zero(t, receipts)
		var account types.Tenant
		require.NoError(t, db.First(&account, k.TenantID).Error)
		require.EqualValues(t, 100, account.StorageUsed)
	})
}
