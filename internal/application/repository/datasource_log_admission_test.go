package repository

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/testutil/syncdb"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestSyncLogAdmissionInsertAndReservationRollbackTogether(t *testing.T) {
	db := syncdb.Open(t, "postgres")
	require.NoError(t, db.AutoMigrate(&types.SystemSetting{}))
	ds := &types.DataSource{
		ID: uuid.NewString(), TenantID: 1, KnowledgeBaseID: "kb",
		Name: "isolated", Type: types.ConnectorTypeFeishu, Status: types.DataSourceStatusActive,
	}
	require.NoError(t, db.Create(ds).Error)
	denied := errors.New("controlled post-insert reservation failure")
	calls := 0
	ctx := types.WithSyncLogAdmissionGuard(context.Background(), ds.ID,
		func(tx *gorm.DB, actual *types.DataSource, log *types.SyncLog, reserve bool) (bool, error) {
			calls++
			require.Equal(t, ds.ID, actual.ID)
			if !reserve {
				return false, nil
			}
			require.NotEmpty(t, log.ID)
			var count int64
			require.NoError(t, tx.Model(&types.SyncLog{}).Where("id=?", log.ID).Count(&count).Error)
			require.EqualValues(t, 1, count, "real SyncLog exists in this same transaction")
			require.NoError(t, tx.Create(&types.SystemSetting{
				Key: "fixture-reservation", Value: types.JSON(`{}`),
				ValueType: "string", Category: "integration",
			}).Error)
			return false, denied
		})
	log := &types.SyncLog{
		DataSourceID: ds.ID, TenantID: ds.TenantID,
		Trigger: "manual", Status: types.SyncLogStatusRunning,
	}
	created, err := NewSyncLogRepository(db).CreateIfNoRunning(ctx, log)
	require.ErrorIs(t, err, denied)
	require.False(t, created)
	require.Equal(t, 2, calls)
	for _, model := range []any{&types.SyncLog{}, &types.SystemSetting{}} {
		var count int64
		require.NoError(t, db.Model(model).Count(&count).Error)
		require.Zero(t, count)
	}
	require.False(t, types.RetainSyncLogOnEnqueueFailure(ctx, log))
}

func TestSyncLogAdmissionPreflightRejectsBeforeExistingRunShortcut(t *testing.T) {
	db := syncdb.Open(t, "postgres")
	ds := &types.DataSource{
		ID: uuid.NewString(), TenantID: 1, KnowledgeBaseID: "kb",
		Name: "isolated", Type: types.ConnectorTypeFeishu, Status: types.DataSourceStatusActive,
	}
	require.NoError(t, db.Create(ds).Error)
	existing := &types.SyncLog{DataSourceID: ds.ID, TenantID: ds.TenantID, Status: types.SyncLogStatusRunning}
	require.NoError(t, db.Create(existing).Error)
	denied := errors.New("already consumed immutable canary reservation")
	ctx := types.WithSyncLogAdmissionGuard(context.Background(), ds.ID,
		func(_ *gorm.DB, _ *types.DataSource, _ *types.SyncLog, reserve bool) (bool, error) {
			require.False(t, reserve)
			return false, denied
		})
	next := &types.SyncLog{DataSourceID: ds.ID, TenantID: ds.TenantID, Status: types.SyncLogStatusRunning}
	created, err := NewSyncLogRepository(db).CreateIfNoRunning(ctx, next)
	require.False(t, created)
	require.ErrorIs(t, err, denied, "cannot masquerade a second request as existing-run success")
}
