package repository

import (
	"context"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestReparseSupportedQuiescentSpansPostgres(t *testing.T) {
	db := reparseCleanupPG(t)
	for _, status := range []string{
		types.SpanStatusDone, types.SpanStatusSkipped, types.SpanStatusPending,
		types.SpanStatusRunning, types.SpanStatusFailed, types.SpanStatusCancelled, "unexpected",
	} {
		t.Run(status, func(t *testing.T) {
			r, k, ctx := newReparseRaceFixture(t, db)
			q := db.Model(&types.KnowledgeProcessingSpan{}).
				Where("knowledge_id=? AND attempt=1", k.ID).Update("status", status)
			require.NoError(t, q.Error)
			require.EqualValues(t, 1, q.RowsAffected)
			run, err := r.PrepareReparseCleanup(ctx, k, 1, strings.Repeat("a", 64))
			t.Logf("status=%s error=%v prepared=%t", status, err, err == nil && run != nil)
			var count int64
			require.NoError(t, db.Model(&types.KnowledgeReparseCleanup{}).
				Where("knowledge_id=?", k.ID).Count(&count).Error)
			if status == types.SpanStatusDone || status == types.SpanStatusSkipped ||
				status == types.SpanStatusFailed || status == types.SpanStatusCancelled {
				require.NoError(t, err)
				require.EqualValues(t, 1, count)
			} else {
				require.ErrorIs(t, err, types.ErrReparseCleanupReview)
				require.Zero(t, count)
			}
			var current types.Knowledge
			var tenant types.Tenant
			require.NoError(t, db.First(&current, "id=?", k.ID).Error)
			require.NoError(t, db.First(&tenant, "id=?", k.TenantID).Error)
			require.Equal(t, ReparseCleanupSnapshot(k), ReparseCleanupSnapshot(&current))
			require.EqualValues(t, 100, tenant.StorageUsed)
		})
	}
}

func TestReparseReplacementSourceCASPostgres(t *testing.T) {
	db := reparseCleanupPG(t)
	for _, mode := range []string{"normal", "source_changed", "cleanup_won"} {
		t.Run(mode, func(t *testing.T) {
			r, k, ctx := newReparseRaceFixture(t, db)
			require.NoError(t, r.CheckReparseReplacement(ctx, k))
			if mode == "source_changed" {
				q := db.Model(&types.Knowledge{}).Where("id=?", k.ID).Update("file_path", "other-source")
				require.NoError(t, q.Error)
				require.EqualValues(t, 1, q.RowsAffected)
			}
			if mode == "cleanup_won" {
				_, err := r.PrepareReparseCleanup(ctx, k, 1, strings.Repeat("b", 64))
				require.NoError(t, err)
			}
			values := map[string]interface{}{"file_path": "new-source", "file_hash": "new-hash", "file_size": int64(3)}
			var err error
			// Identical call selection to ReplaceKnowledgeFile. The old repository
			// lacks the optional CAS and performs its former unconditional update.
			if guarded, ok := interface{}(r).(interface {
				UpdateReparseReplacementSource(context.Context, *types.Knowledge, map[string]interface{}) error
			}); ok {
				err = guarded.UpdateReparseReplacementSource(ctx, k, values)
			} else {
				err = r.UpdateKnowledgeColumns(ctx, k.ID, values)
			}
			var current types.Knowledge
			var tenant types.Tenant
			require.NoError(t, db.First(&current, "id=?", k.ID).Error)
			require.NoError(t, db.First(&tenant, "id=?", k.TenantID).Error)
			t.Logf("mode=%s error=%v original_kept=%t size=%d used=%d", mode, err, current.FilePath == k.FilePath,
				current.StorageSize, tenant.StorageUsed)
			if mode == "normal" {
				require.NoError(t, err)
				require.Equal(t, "new-source", current.FilePath)
				require.Equal(t, "new-hash", current.FileHash)
				require.EqualValues(t, 3, current.FileSize)
			} else {
				require.ErrorIs(t, err, types.ErrReparseCleanupReview)
				if mode == "source_changed" {
					require.Equal(t, "other-source", current.FilePath)
				} else {
					require.Equal(t, k.FilePath, current.FilePath)
				}
			}
			require.EqualValues(t, 20, current.StorageSize)
			require.EqualValues(t, 100, tenant.StorageUsed)
		})
	}
}
