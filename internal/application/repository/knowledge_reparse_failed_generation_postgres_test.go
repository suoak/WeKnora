package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func newReparseFailedPGFixture(t *testing.T, db *gorm.DB) (*knowledgeRepository, *types.Knowledge, context.Context) {
	t.Helper()
	r, k, ctx := newReparseRaceFixture(t, db)
	require.NoError(t, db.Model(&types.Knowledge{}).Where("id=?", k.ID).Updates(map[string]any{
		"parse_status": types.ParseStatusFinalizing, "pending_subtasks_count": 1,
		"file_name": "source.txt", "file_type": "txt", "file_size": int64(10),
		"file_hash": strings.Repeat("a", 32), "channel": "web",
	}).Error)
	require.NoError(t, db.First(k, "id=?", k.ID).Error)
	return r, k, ctx
}

func addReparseFailedRootAndChildren(t *testing.T, db *gorm.DB, kid string) string {
	t.Helper()
	// newReparseRaceFixture already creates the terminal root for attempt 1.
	var roots []types.KnowledgeProcessingSpan
	require.NoError(t, db.Where("knowledge_id=? AND attempt=? AND kind=?", kid, 1, types.SpanKindRoot).
		Find(&roots).Error)
	require.Len(t, roots, 1, "failed-generation fixture must reuse the unique existing root")
	require.Empty(t, roots[0].ParentSpanID)
	require.Equal(t, types.SpanStatusDone, roots[0].Status)
	rootID := roots[0].SpanID
	require.NotEmpty(t, rootID)
	addReparseSpan(t, db, kid, types.SpanKindStage, types.SpanStatusFailed, rootID)
	addReparseSpan(t, db, kid, types.SpanKindSubSpan, types.SpanStatusCancelled, rootID)
	return rootID
}

func TestReparseFailedGenerationPostgresAdmission(t *testing.T) {
	db := reparseCleanupPG(t)
	r, k, ctx := newReparseFailedPGFixture(t, db)
	addReparseFailedRootAndChildren(t, db, k.ID)
	payload := fmt.Sprintf(`{"op":"ingest","knowledge_id":%q,"attempt":1,"language":"zh-CN"}`, k.ID)
	original := createOriginalReparseOp(t, db, k, payload, 1)
	run, err := r.PrepareReparseCleanup(ctx, k, 1, strings.Repeat("a", 64))
	require.NoError(t, err)
	require.NotNil(t, run)
	require.Equal(t, "prepared", run.State)
	require.Equal(t, 1, run.Attempt)
	var retained []types.ReparseOriginalOp
	require.NoError(t, json.Unmarshal(run.OriginalOps, &retained))
	require.Len(t, retained, 1)
	require.Equal(t, original.ID, retained[0].Row.ID)
	require.Equal(t, 1, retained[0].Row.FailCount)
	require.Equal(t, []byte(original.Payload), retained[0].PayloadBytes)
	var failedSpans int64
	require.NoError(t, db.Model(&types.KnowledgeProcessingSpan{}).
		Where("knowledge_id=? AND status IN ?", k.ID, []string{types.SpanStatusFailed, types.SpanStatusCancelled}).
		Count(&failedSpans).Error)
	require.EqualValues(t, 2, failedSpans)
	var receipts int64
	require.NoError(t, db.Model(&types.KnowledgeReparseCleanup{}).Where("knowledge_id=?", k.ID).Count(&receipts).Error)
	require.EqualValues(t, 1, receipts)
	_, err = r.PrepareReparseCleanup(ctx, k, 1, strings.Repeat("a", 64))
	require.ErrorIs(t, err, types.ErrReparseCleanupReview)

	for _, test := range []struct {
		name    string
		fail    int
		claimed bool
		extraOp string
		span    string
	}{
		{name: "fail_budget_six", fail: types.WikiMaxFailRetries + 1},
		{name: "negative_fail", fail: -1},
		{name: "claimed", fail: 1, claimed: true},
		{name: "unknown_span", fail: 1, span: "unknown"},
		{name: "running_span", fail: 1, span: types.SpanStatusRunning},
		{name: "source_block", fail: 1, extraOp: "wikistate"},
		{name: "derived_refresh", fail: 1, extraOp: "derived"},
	} {
		t.Run(test.name, func(t *testing.T) {
			r, k, ctx := newReparseFailedPGFixture(t, db)
			rootID := addReparseFailedRootAndChildren(t, db, k.ID)
			if test.span != "" {
				addReparseSpan(t, db, k.ID, types.SpanKindStage, test.span, rootID)
			}
			p := fmt.Sprintf(`{"op":"ingest","knowledge_id":%q,"attempt":1,"language":"zh-CN"}`, k.ID)
			if test.extraOp == "derived" {
				p = fmt.Sprintf(`{"op":"ingest","knowledge_id":%q,"attempt":1,"derived_refresh_only":true}`, k.ID)
			}
			original := createOriginalReparseOp(t, db, k, p, test.fail)
			if test.claimed {
				now := time.Now().UTC()
				require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=?", original.ID).
					Update("claimed_at", now).Error)
			}
			if test.extraOp == "wikistate" {
				require.NoError(t, db.Create(&types.TaskPendingOp{
					TenantID: k.TenantID, TaskType: "wiki:state", Scope: wikiStateScope,
					ScopeID: k.KnowledgeBaseID, DedupKey: k.KnowledgeBaseID, Op: "blocked",
					Payload: json.RawMessage(`{"reason":"source_verification_required"}`),
				}).Error)
			}
			_, err := r.PrepareReparseCleanup(ctx, k, 1, strings.Repeat("a", 64))
			require.ErrorIs(t, err, types.ErrReparseCleanupReview)
			var kept types.TaskPendingOp
			require.NoError(t, db.First(&kept, original.ID).Error)
			require.Equal(t, test.fail, kept.FailCount)
			require.Equal(t, original.Payload, kept.Payload)
			var receipts int64
			require.NoError(t, db.Model(&types.KnowledgeReparseCleanup{}).Where("knowledge_id=?", k.ID).
				Count(&receipts).Error)
			require.Zero(t, receipts)
		})
	}

	t.Run("kb_row_lock_timeout_reports_busy_without_receipt_then_releases", func(t *testing.T) {
		r, k, ctx := newReparseFailedPGFixture(t, db)
		addReparseFailedRootAndChildren(t, db, k.ID)
		createOriginalReparseOp(t, db, k,
			fmt.Sprintf(`{"op":"ingest","knowledge_id":%q,"attempt":1}`, k.ID), 1)
		pool, err := db.DB()
		require.NoError(t, err)
		tx, err := pool.BeginTx(ctx, nil)
		require.NoError(t, err)
		var lockedID string
		require.NoError(t, tx.QueryRowContext(ctx,
			"SELECT id FROM knowledge_bases WHERE id=$1 FOR UPDATE", k.KnowledgeBaseID).Scan(&lockedID))
		started := time.Now()
		_, err = r.PrepareReparseCleanup(ctx, k, 1, strings.Repeat("a", 64))
		elapsed := time.Since(started)
		require.ErrorIs(t, err, types.ErrReparseCleanupBusy)
		require.Less(t, elapsed, 12*time.Second, "admission lock wait must be bounded")
		var receipts int64
		require.NoError(t, db.Model(&types.KnowledgeReparseCleanup{}).Where("knowledge_id=?", k.ID).
			Count(&receipts).Error)
		require.Zero(t, receipts)
		var kept types.TaskPendingOp
		require.NoError(t, db.Where("scope_id=? AND dedup_key=?", k.KnowledgeBaseID, k.ID).Take(&kept).Error)
		require.Equal(t, 1, kept.FailCount)
		require.NoError(t, tx.Rollback())
		run, err := r.PrepareReparseCleanup(ctx, k, 1, strings.Repeat("a", 64))
		require.NoError(t, err)
		require.NotNil(t, run)
		require.Equal(t, "prepared", run.State)
	})
}
