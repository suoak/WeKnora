package feishusynccontrol

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type failOneIncidentCASHook struct {
	fail            atomic.Bool
	afterRetirement func(context.Context)
}

func (h *failOneIncidentCASHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *failOneIncidentCASHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func (h *failOneIncidentCASHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		script := ""
		if cmd.Name() == "eval" && len(cmd.Args()) > 1 {
			script, _ = cmd.Args()[1].(string)
		}
		if strings.Contains(script, "SYSTEM_MIGRATION_STATE_INVALID") && h.fail.CompareAndSwap(true, false) {
			return errors.New("controlled incident CAS failure before Redis execution")
		}
		err := next(ctx, cmd)
		if err == nil && strings.Contains(script, "SYSTEM_PREPARED_RETIREMENT_CHANGED") && h.afterRetirement != nil {
			callback := h.afterRetirement
			h.afterRetirement = nil
			callback(ctx)
		}
		return err
	}
}

func TestIncidentPreparedRedisFailureNeedsFreshPlanAndFencesDelayedOldCAS(t *testing.T) {
	f, m, private, ctx := prepareIncidentLifecycleTest(t)
	plan, err := m.PlanIncidentAck(ctx, f.source.ID, f.owner.ID)
	require.NoError(t, err)
	digest, err := RecoveryDigest(plan)
	require.NoError(t, err)
	approval := incidentApprovalForTest(t, private, m, plan, "feishu_automatic_incident_ack_v1", digest)
	hook := &failOneIncidentCASHook{}
	hook.fail.Store(true)
	m.controller.Client.(*redis.Client).AddHook(hook)
	require.ErrorContains(t, m.AcknowledgeIncident(ctx, plan, approval, f.owner.ID), "controlled incident CAS failure")
	old, err := readSystemReceipt(ctx, f.db)
	require.NoError(t, err)
	require.Equal(t, "prepared", old.Phase)
	require.Equal(t, plan.Epoch, old.Epoch)
	require.Equal(t, old.PriorStateJSON, m.controller.Client.Get(ctx, m.controller.prefix+"system_service").Val())
	var frozenBefore types.SystemSetting
	require.NoError(t, f.db.First(&frozenBefore, "key=?", systemServiceSetting+".epoch."+old.Epoch).Error)
	// No automatic replay of the failed human approval.
	nativeAutomaticStable(t, m.system)
	require.Error(t, m.controller.Step(context.Background()))
	require.Zero(t, m.controller.Client.Exists(ctx, m.controller.prefix+"system_commit:"+old.Epoch).Val())
	next, err := m.PlanIncidentAck(ctx, f.source.ID, f.owner.ID)
	require.NoError(t, err)
	require.Equal(t, old.Epoch, next.SupersededPreparedEpoch)
	require.NotEqual(t, old.Epoch, next.Epoch)
	nextDigest, err := RecoveryDigest(next)
	require.NoError(t, err)
	nextApproval := incidentApprovalForTest(t, private, m, next, "feishu_automatic_incident_ack_v1", nextDigest)
	hook.afterRetirement = func(probe context.Context) {
		// Same process, same healthy inventory, BEFORE the new root is written:
		// the old CAS must fail on the durable reference fence itself.
		proof, err := m.system.health(probe)
		require.NoError(t, err)
		err = m.system.commitPreparedIncidentReceipt(probe, proof, old)
		require.ErrorContains(t, err, "SYSTEM_COMMIT_REFERENCE_EXISTS")
		require.Equal(t, old.PriorStateJSON,
			m.controller.Client.Get(probe, m.controller.prefix+"system_service").Val())
	}
	require.NoError(t, m.AcknowledgeIncident(ctx, next, nextApproval, f.owner.ID))
	current, err := readSystemReceipt(ctx, f.db)
	require.NoError(t, err)
	require.Equal(t, next.Epoch, current.Epoch)
	require.Equal(t, "active", current.Phase)
	retired := m.controller.Client.Get(ctx, m.controller.prefix+"system_commit:"+old.Epoch).Val()
	require.True(t, strings.HasPrefix(retired, "retired:"))
	var frozenAfter types.SystemSetting
	require.NoError(t, f.db.First(&frozenAfter, "key=?", frozenBefore.Key).Error)
	require.Equal(t, frozenBefore.Value, frozenAfter.Value)
	require.Zero(t, m.controller.Client.Exists(ctx, m.controller.Guard.PermitKey()).Val())
}

func TestIncidentPreparedRedisCommitSQLAckFailureCompletesLookupWithoutCASReplay(t *testing.T) {
	f, m, private, ctx := prepareIncidentLifecycleTest(t)
	plan, err := m.PlanIncidentAck(ctx, f.source.ID, f.owner.ID)
	require.NoError(t, err)
	digest, err := RecoveryDigest(plan)
	require.NoError(t, err)
	approval := incidentApprovalForTest(t, private, m, plan, "feishu_automatic_incident_ack_v1", digest)
	var fail atomic.Bool
	fail.Store(true)
	const callback = "test:fail_incident_active_ack"
	require.NoError(t, f.db.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
		if values, ok := tx.Statement.Dest.(map[string]interface{}); ok {
			if raw, ok := values["value"].(types.JSON); ok && strings.Contains(string(raw), `"phase":"active"`) &&
				strings.Contains(string(raw), `"incident_operation":"incident_ack"`) &&
				fail.CompareAndSwap(true, false) {
				_ = tx.AddError(errors.New("controlled incident SQL ack failure"))
			}
		}
	}))
	t.Cleanup(func() { require.NoError(t, f.db.Callback().Update().Remove(callback)) })
	require.ErrorContains(
		t, m.AcknowledgeIncident(ctx, plan, approval, f.owner.ID), "controlled incident SQL ack failure",
	)
	prepared, err := readSystemReceipt(ctx, f.db)
	require.NoError(t, err)
	require.Equal(t, "prepared", prepared.Phase)
	reference := m.controller.Client.Get(ctx, m.controller.prefix+"system_commit:"+prepared.Epoch).Val()
	journalCount := m.controller.Client.XLen(ctx, m.controller.prefix+"system_journal").Val()
	require.NotEmpty(t, reference)
	require.Equal(t, incidentCanaryMarker, m.controller.Client.Get(ctx, m.controller.prefix+"trip").Val())
	_, lookupErr := m.PlanIncidentAck(ctx, f.source.ID, f.owner.ID)
	require.Error(t, lookupErr)
	code, epoch := IncidentFailureDetails(lookupErr)
	require.Equal(t, "incident_prepared_lookup_required", code)
	require.Equal(t, prepared.Epoch, epoch)
	nativeAutomaticStable(t, m.system)
	// Controller Step is the production lookup entry; before the complete
	// runtime slice it remains outbound closed even after historical SQL ack.
	_ = m.controller.Step(context.Background())
	active, err := readSystemReceipt(ctx, f.db)
	require.NoError(t, err)
	require.Equal(t, "active", active.Phase)
	require.Equal(t, prepared.Epoch, active.Epoch)
	require.Equal(t, reference, m.controller.Client.Get(ctx, m.controller.prefix+"system_commit:"+prepared.Epoch).Val())
	require.GreaterOrEqual(t, m.controller.Client.XLen(ctx, m.controller.prefix+"system_journal").Val(), journalCount)
	// No duplicate migration: the commit reference still names the same one event.
	require.Error(t, m.AcknowledgeIncident(ctx, plan, approval, f.owner.ID))
}
