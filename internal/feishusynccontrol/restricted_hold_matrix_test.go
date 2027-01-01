package feishusynccontrol

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type unavailableHoldClient struct {
	redis.UniversalClient
	failure error
}

func (c unavailableHoldClient) Get(context.Context, string) *redis.StringCmd {
	return redis.NewStringResult("", c.failure)
}

func TestRestrictedReconcileTargetRefusalAndDependencyMatrix(t *testing.T) {
	f, m, private, web := incidentPublishedHold(t)
	old := time.Now().UTC().Add(-26 * time.Hour)
	log := types.SyncLog{
		ID: uuid.NewString(), DataSourceID: f.source.ID, TenantID: f.tenant.ID,
		Status: types.SyncLogStatusRunning, ExecutionGeneration: 5, Trigger: "scheduled",
		StartedAt: old, UpdatedAt: old,
	}
	require.NoError(t, f.db.Create(&log).Error)
	rollback := errors.New("rollback isolated matrix mutation")
	dependency := errors.New("synthetic Redis unavailable")
	for _, name := range []string{
		"old_run", "paused", "revoked", "non_feishu", "deleted_log",
		"receipt_unavailable", "redis_unavailable", "no_manager",
	} {
		t.Run(name, func(t *testing.T) {
			client := m.system.c.Client
			defer func() { m.system.c.Client = client; InstallRecovery(m) }()
			require.ErrorIs(t, f.db.Transaction(func(tx *gorm.DB) error {
				source := f.source
				switch name {
				case "paused":
					source.Status = types.DataSourceStatusPaused
					require.NoError(t, tx.Model(&source).Update("status", source.Status).Error)
				case "revoked":
					require.NoError(t, tx.Where("tenant_id=? AND user_id=?", f.tenant.ID, f.owner.ID).
						Delete(&types.TenantMember{}).Error)
				case "non_feishu":
					source.Type = "unrelated"
				case "deleted_log":
					require.NoError(t, tx.Delete(&types.SyncLog{}, "id=?", log.ID).Error)
				case "receipt_unavailable":
					require.NoError(t, tx.Where("key=?", systemServiceSetting).Delete(&types.SystemSetting{}).Error)
				case "redis_unavailable":
					m.system.c.Client = unavailableHoldClient{UniversalClient: client, failure: dependency}
				case "no_manager":
					InstallRecovery(nil)
				}
				hold, err := CheckRestrictedReconcileHold(context.Background(), tx, &source, &log)
				if name == "receipt_unavailable" || name == "redis_unavailable" {
					require.Error(t, err)
					require.False(t, hold)
				} else {
					require.NoError(t, err, "known refusal must not stop the reconciliation page")
					require.Equal(t, name == "old_run", hold)
				}
				return rollback
			}), rollback)
			var retained types.SyncLog
			require.NoError(t, f.db.First(&retained, "id=?", log.ID).Error)
			require.Equal(t, log.Status, retained.Status)
			require.Equal(t, log.ExecutionGeneration, retained.ExecutionGeneration)
		})
	}

	plan, err := m.PlanScopedPromote(web, f.source.ID, f.owner.ID)
	require.NoError(t, err)
	require.NoError(t, m.PromoteScopedService(web, plan, signScopedForTest(t, m, private, plan), f.owner.ID))
	hold, err := CheckRestrictedReconcileHold(context.Background(), f.db, &f.source, &log)
	require.NoError(t, err)
	require.False(t, hold, "ordinary target failure in scoped_normal is not a restricted hold")
}

func TestRestrictedReconcileReservedCanaryIsNotExempt(t *testing.T) {
	f, m, private, web := prepareIncidentLifecycleTest(t)
	plan, err := m.PlanIncidentAck(web, f.source.ID, f.owner.ID)
	require.NoError(t, err)
	digest, err := RecoveryDigest(plan)
	require.NoError(t, err)
	require.NoError(t, m.AcknowledgeIncident(web, plan,
		incidentApprovalForTest(t, private, m, plan, "feishu_automatic_incident_ack_v1", digest), f.owner.ID))
	// The same real transactional reservation used by the scheduler is required.
	log := types.SyncLog{
		DataSourceID: f.source.ID, TenantID: f.tenant.ID,
		Status: types.SyncLogStatusRunning, Trigger: "manual", StartedAt: time.Now().UTC(),
	}
	admission := BindAutomaticSyncLogAdmission(web, f.source.ID, f.config, false)
	created, err := repository.NewSyncLogRepository(f.db).CreateIfNoRunning(admission, &log)
	require.NoError(t, err)
	require.True(t, created)
	require.NoError(t, m.controller.Step(context.Background()))
	hold, err := CheckRestrictedReconcileHold(context.Background(), f.db, &f.source, &log)
	require.NoError(t, err)
	require.False(t, hold)
}
