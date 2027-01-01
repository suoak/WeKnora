package feishusynccontrol

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/feishusafety"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestIncidentApprovalWindowAndExecutionWindowAreIndependent(t *testing.T) {
	now := time.Now().UnixMilli()
	plan := IncidentAckPlan{
		PlanID: uuid.NewString(), Epoch: uuid.NewString(),
		CreatedMS: now - 10*60*1000, ExpiresMS: now + 4*60*1000,
	}
	approval := AutomaticIncidentApproval{ExpiresMS: plan.ExpiresMS}
	require.NoError(t, validateIncidentPlanWindow(plan, approval))
	plan.CreatedMS = now + 1000 // bounded multi-process wall-clock difference
	plan.ExpiresMS = plan.CreatedMS + incidentApprovalWindowMS
	approval.ExpiresMS = plan.ExpiresMS
	require.NoError(t, validateIncidentPlanWindow(plan, approval))
	plan.CreatedMS = now + incidentClockSkewMS + 10000
	require.Error(t, validateIncidentPlanWindow(plan, approval))
	plan.CreatedMS, plan.ExpiresMS = now, now+incidentApprovalWindowMS+1
	approval.ExpiresMS = plan.ExpiresMS
	require.Error(t, validateIncidentPlanWindow(plan, approval))
}

// Full candidate sequence: real reserved SyncLog and first generation claim.
// Approval admission expires during this test, but the already-effective
// receipt retains only its original immutable five-minute execution window.
func TestApprovedRetryEffectiveReceiptSurvivesApprovalExpiryWithoutExtendingExecution(t *testing.T) {
	f, m, private, web := prepareIncidentLifecycleTest(t)
	failure := map[string]any{
		"source_resource_id": "fixture-root", "external_id": "failed-object",
		"code": "feishu_document_permission_denied", "source_version": "1782353621", "attempts": 1,
	}
	entry := types.SyncDocumentDeferral{SourceResourceID: "fixture-root", ExternalID: "failed-object"}
	cursor := &types.SyncCursor{ConnectorCursor: map[string]interface{}{
		"feishu_failed_documents_v1": map[string]any{entry.Key(): failure},
	}}
	raw, err := json.Marshal(cursor)
	require.NoError(t, err)
	require.NoError(t, f.db.Model(&types.DataSource{}).Where("id=?", f.source.ID).
		Update("last_sync_cursor", types.JSON(raw)).Error)
	nativeAutomaticStable(t, m.system)
	plan, err := m.PlanIncidentAck(web, f.source.ID, f.owner.ID)
	require.NoError(t, err)
	digest, err := RecoveryDigest(plan)
	require.NoError(t, err)
	approval := incidentApprovalForTest(t, private, m, plan, "feishu_automatic_incident_ack_v1", digest)
	approval.ExpiresMS = time.Now().Add(5 * time.Second).UnixMilli()
	approval.Signature = ""
	canonical, err := recoveryCanonical(approval)
	require.NoError(t, err)
	approval.Signature = hex.EncodeToString(ed25519.Sign(private, canonical))
	require.NoError(t, m.AcknowledgeIncident(web, plan, approval, f.owner.ID))
	require.Eventually(t, func() bool { return m.controller.Step(context.Background()) == nil },
		3*time.Second, 100*time.Millisecond)
	logs := repository.NewSyncLogRepository(f.db)
	log := &types.SyncLog{
		DataSourceID: f.source.ID, TenantID: f.tenant.ID,
		Trigger: "manual", Status: types.SyncLogStatusRunning,
	}
	admitted, err := logs.CreateIfNoRunning(
		BindAutomaticSyncLogAdmission(web, f.source.ID, f.config, false), log)
	require.NoError(t, err)
	require.True(t, admitted)
	work, _, err := PrepareAutomaticSourceExecution(context.Background(), f.source.ID, log.ID, f.tenant.ID)
	require.NoError(t, err)
	owner, claimed, err := logs.(interfaces.SyncExecutionRepository).
		ClaimExecution(work, f.source.ID, log.ID, f.tenant.ID)
	require.NoError(t, err)
	require.True(t, claimed)
	work = types.WithSyncExecution(work, owner)
	work = feishusafety.WithRecoveryExecution(work, f.config, log.ID, owner.Generation)
	work, err = m.system.bindSource(work, f.source.ID, f.config)
	require.NoError(t, err)
	stateBefore, _, err := m.system.current(context.Background())
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_ = m.controller.Step(context.Background())
		return time.Now().UnixMilli() > approval.ExpiresMS
	}, 7*time.Second, 100*time.Millisecond)
	allowed, err := m.ApprovedRetryTarget(work, f.source.ID, "fixture-root", "failed-object",
		"feishu_document_permission_denied", "1782353621", 1)
	require.NoError(t, err)
	require.True(t, allowed)
	stateAfter, _, err := m.system.current(context.Background())
	require.NoError(t, err)
	require.Equal(t, stateBefore.CanaryStartedMS, stateAfter.CanaryStartedMS)
	require.Less(t, time.Now().UnixMilli()-stateAfter.CanaryStartedMS, incidentCanaryWindowMS)
}
