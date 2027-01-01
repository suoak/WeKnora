package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/feishusafety"
	"github.com/Tencent/WeKnora/internal/feishusynccontrol"
	"github.com/Tencent/WeKnora/internal/testutil/feishucontinuity"
	"github.com/Tencent/WeKnora/internal/testutil/syncdb"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Exercises actual ManualSync enqueue-failure handling with the private
// transactional retention proof. The control package's private-PG tests verify
// that only a genuine immutable canary reservation produces that proof.
func TestManualEnqueueUncertainRetainsDurableRunWithoutInlineClaim(t *testing.T) {
	db := syncdb.Open(t, "sqlite")
	sources := repository.NewDataSourceRepository(db)
	logs := repository.NewSyncLogRepository(db)
	ds := &types.DataSource{
		ID: uuid.NewString(), TenantID: 1, KnowledgeBaseID: "kb",
		Name: "isolated-enqueue", Type: types.ConnectorTypeFeishuDrive,
		Status: types.DataSourceStatusActive, LegacyAccessState: "unmanaged",
		Config: types.JSON(`{"resource_ids":["synthetic-folder"],"settings":{}}`),
	}
	require.NoError(t, sources.Create(context.Background(), ds))
	feishucontinuity.Activate(t, ds.ID, func(context.Context, string) (feishusynccontrol.RecoveryFacts, error) {
		fp, err := feishusafety.SourceConfigFingerprint(ds.ID, ds.KnowledgeBaseID, ds.Type,
			ds.LegacyAccessState, ds.TenantID, ds.Config)
		return feishusynccontrol.RecoveryFacts{
			SourceID: ds.ID, ConfigSHA256: fp,
			FactsSHA256: strings.Repeat("c", 64), Eligible: true, SelectedResourceCount: 1,
		}, err
	})
	var inserted string
	ctx := types.WithSyncLogAdmissionGuard(context.Background(), ds.ID,
		func(_ *gorm.DB, _ *types.DataSource, log *types.SyncLog, reserve bool) (bool, error) {
			if reserve {
				inserted = log.ID
			}
			return reserve, nil
		})
	svc := &DataSourceService{dsRepo: sources, syncLogRepo: logs}
	lostReply := errors.New("injected lost queue response")
	calls := 0
	log, err := svc.manualSyncUsing(ctx, ds.ID, func(_ *asynq.Task, _ ...asynq.Option) (*asynq.TaskInfo, error) {
		calls++
		var count int64
		require.NoError(t, db.Model(&types.SyncLog{}).Where("id=?", inserted).Count(&count).Error)
		require.EqualValues(t, 1, count, "real SyncLog commit precedes uncertain queue I/O")
		return nil, lostReply
	})
	require.Nil(t, log)
	require.ErrorIs(t, err, lostReply)
	var uncertain *feishusynccontrol.CanaryEnqueueUncertainError
	require.ErrorAs(t, err, &uncertain)
	require.Equal(t, inserted, uncertain.SyncLogID)
	require.EqualError(t, err, "manual_canary_enqueue_unconfirmed")
	require.Equal(t, 1, calls)
	stored, err := logs.FindByDataSource(context.Background(), ds.ID, 10, 0)
	require.NoError(t, err)
	require.Len(t, stored, 1)
	require.Equal(t, inserted, stored[0].ID)
	require.Equal(t, types.SyncLogStatusRunning, stored[0].Status)
	require.Zero(t, stored[0].ExecutionGeneration, "no inline cleanup claim may consume generation 1")
	require.False(t, stored[0].ExecutionClaimed)
	require.Nil(t, stored[0].FinishedAt)
	current, err := sources.FindByID(context.Background(), ds.ID)
	require.NoError(t, err)
	require.Equal(t, types.DataSourceStatusActive, current.Status)
}
