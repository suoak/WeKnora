package repository

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/testutil/syncdb"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestOrphanGuardRunsBeforeWritesAndDoesNotAffectExecutionFinalizer(t *testing.T) {
	for _, mode := range []string{"hold", "dependency_error", "ordinary", "execution_finalizer"} {
		t.Run(mode, func(t *testing.T) {
			db := syncdb.Open(t, "sqlite")
			ctx := context.Background()
			source := &types.DataSource{
				ID: uuid.NewString(), TenantID: 1,
				Status: types.DataSourceStatusActive, Config: types.JSON(`{}`),
				LastSyncCursor: types.JSON(`{"preserve":true}`),
			}
			require.NoError(t, db.Create(source).Error)
			old := time.Now().UTC().Add(-26 * time.Hour)
			log := &types.SyncLog{
				ID: uuid.NewString(), DataSourceID: source.ID, TenantID: source.TenantID,
				Status: types.SyncLogStatusRunning, ExecutionGeneration: 5, StartedAt: old, UpdatedAt: old,
			}
			require.NoError(t, db.Create(log).Error)
			var beforeSource types.DataSource
			var beforeLog types.SyncLog
			require.NoError(t, db.First(&beforeSource, "id=?", source.ID).Error)
			require.NoError(t, db.First(&beforeLog, "id=?", log.ID).Error)
			probeErr := errors.New("receipt or Redis unavailable")
			calls := 0
			guard := func(
				call context.Context, tx *gorm.DB, ds *types.DataSource, snapshot *types.SyncLog,
			) (bool, error) {
				calls++
				require.Equal(t, source.ID, ds.ID)
				require.Equal(t, log.ID, snapshot.ID)
				var stillRunning types.SyncLog
				require.NoError(t, tx.WithContext(call).First(&stillRunning, "id=?", log.ID).Error)
				require.Equal(t, types.SyncLogStatusRunning, stillRunning.Status)
				if mode == "dependency_error" {
					return false, probeErr
				}
				return mode == "hold", nil
			}
			repo := NewSyncLogRepository(db).(*SyncLogRepository)
			var changed bool
			var err error
			if mode == "execution_finalizer" {
				changed, err = repo.FinalizeReleasedExecution(ctx, log)
				require.Zero(t, calls)
			} else {
				changed, err = repo.ReconcileOrphanWithGuard(ctx, log, guard)
				require.Equal(t, 1, calls)
			}
			if mode == "dependency_error" {
				require.ErrorIs(t, err, probeErr)
			} else {
				require.NoError(t, err)
			}
			var afterSource types.DataSource
			var afterLog types.SyncLog
			require.NoError(t, db.First(&afterSource, "id=?", source.ID).Error)
			require.NoError(t, db.First(&afterLog, "id=?", log.ID).Error)
			if mode == "hold" || mode == "dependency_error" {
				require.False(t, changed)
				require.Equal(t, beforeSource, afterSource)
				require.Equal(t, beforeLog, afterLog)
			} else {
				require.True(t, changed)
				require.Equal(t, types.SyncLogStatusFailed, afterLog.Status)
				require.Equal(t, beforeLog.ExecutionGeneration+1, afterLog.ExecutionGeneration)
			}
		})
	}
}
