package feishusynccontrol

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func incidentApprovalForTest(t *testing.T, private ed25519.PrivateKey, m *RecoveryManager,
	plan IncidentAckPlan, domain string, digest string,
) AutomaticIncidentApproval {
	t.Helper()
	approval := AutomaticIncidentApproval{
		Version: 1, Domain: domain, KeyID: m.keyID,
		PlanSHA256: digest, ActorID: plan.ActorID, Reference: "isolated-review",
		EvidenceSHA256: digestBytes("isolated-acceptance-record"), ExpiresMS: plan.ExpiresMS,
	}
	raw, err := recoveryCanonical(approval)
	require.NoError(t, err)
	approval.Signature = hex.EncodeToString(ed25519.Sign(private, raw))
	return approval
}

func prepareIncidentLifecycleTest(
	t *testing.T, handlers ...asynq.Handler,
) (automaticAuthorityFixture, *RecoveryManager, ed25519.PrivateKey, context.Context) {
	t.Helper()
	f, s, r, _, _ := renewableSQLServiceRuntime(t, handlers...)
	// Only this isolated empty source is renamed to the exact incident target.
	// No existing claim/resource/publication is moved across sources.
	require.NoError(t, f.db.Model(&types.DataSource{}).Where("id=?", f.source.ID).
		Update("id", automaticIncidentTargetSource).Error)
	f.source.ID = automaticIncidentTargetSource
	f.refreshConfig(t)
	m := Recovery()
	public, private, err := ed25519.GenerateKey(rand.Reader) // Test-only key, never installed in production.
	require.NoError(t, err)
	require.NoError(t, m.ConfigureAutomaticIncidentKey(public))
	ctx := context.WithValue(f.userContext(f.owner), types.SystemAdminContextKey, true)
	// A historical latch from a previous process: do not reopen/reset the
	// fixture's Guard or call Trip then clear its permanent local stop.
	require.NoError(t, r.Set(ctx, s.c.prefix+"trip", "feishu_request_permit_unconfirmed", 0).Err())
	require.NoError(t, r.XAdd(ctx, &redis.XAddArgs{
		Stream: s.c.prefix + "audit",
		Values: map[string]any{"event": "trip", "reason": "feishu_request_permit_unconfirmed"},
	}).Err())
	require.ErrorIs(t, s.c.Step(ctx), ErrNotReady)
	return f, m, private, ctx
}

func TestIncidentAckRealTwoPhaseReceiptRetainsUnknownCauseAndIssuesNoRunOrPermit(t *testing.T) {
	f, m, private, ctx := prepareIncidentLifecycleTest(t)
	plan, err := m.PlanIncidentAck(ctx, f.source.ID, f.owner.ID)
	require.NoError(t, err)
	require.True(t, plan.AcceptUnknownRootCause)
	require.True(t, plan.HoldAfterCanary)
	require.Equal(t, []string{f.source.ID}, plan.AllowedSourceIDs)
	digest, err := RecoveryDigest(plan)
	require.NoError(t, err)
	approval := incidentApprovalForTest(t, private, m, plan, "feishu_automatic_incident_ack_v1", digest)
	require.NoError(t, m.AcknowledgeIncident(ctx, plan, approval, f.owner.ID))
	receipt, err := readSystemReceipt(ctx, f.db)
	require.NoError(t, err)
	require.Equal(t, "active", receipt.Phase)
	require.Equal(t, "incident_ack", receipt.IncidentOperation)
	require.Equal(t, "feishu_request_permit_unconfirmed", receipt.OriginalTrip)
	require.Equal(t, plan.OriginalTripAuditID, receipt.OriginalTripAuditID)
	require.Equal(t, incidentCanaryMarker, m.controller.Client.Get(ctx, m.controller.prefix+"trip").Val())
	require.Zero(t, m.controller.Client.Exists(ctx, m.controller.Guard.PermitKey()).Val())
	var count int64
	require.NoError(t, f.db.Model(&types.SyncLog{}).Where("data_source_id=?", f.source.ID).Count(&count).Error)
	require.Zero(t, count, "acknowledge is a safety transition, no inline runner or synthetic SyncLog")
	original, err := m.controller.Client.XRange(
		ctx, m.controller.prefix+"audit", plan.OriginalTripAuditID, plan.OriginalTripAuditID,
	).Result()
	require.NoError(t, err)
	require.Len(t, original, 1)
	require.Equal(t, "feishu_request_permit_unconfirmed", original[0].Values["reason"])
	require.Error(t, m.AcknowledgeIncident(ctx, plan, approval, f.owner.ID), "lost reply is lookup-only, not replay")
	require.False(t, automaticServiceRecoverableTrip(receipt.OriginalTrip))
}

func TestIncidentAckRejectsNewLocalStopForeignSourceAndCrossDomainApproval(t *testing.T) {
	for _, fault := range []string{"local_stop", "foreign_source", "wrong_domain", "unknown_not_accepted", "expired"} {
		t.Run(fault, func(t *testing.T) {
			f, m, private, ctx := prepareIncidentLifecycleTest(t)
			plan, err := m.PlanIncidentAck(ctx, f.source.ID, f.owner.ID)
			require.NoError(t, err)
			domain := "feishu_automatic_incident_ack_v1"
			switch fault {
			case "local_stop":
				m.controller.Guard.CloseLocal()
			case "foreign_source":
				plan.SourceID = uuid.NewString()
			case "wrong_domain":
				domain = "feishu_automatic_scoped_promote_v1"
			case "unknown_not_accepted":
				plan.AcceptUnknownRootCause = false
			case "expired":
				plan.ExpiresMS = time.Now().Add(-time.Second).UnixMilli()
			}
			digest, err := RecoveryDigest(plan)
			require.NoError(t, err)
			approval := incidentApprovalForTest(t, private, m, plan, domain, digest)
			require.Error(t, m.AcknowledgeIncident(ctx, plan, approval, f.owner.ID))
			require.Equal(
				t,
				"feishu_request_permit_unconfirmed",
				m.controller.Client.Get(ctx, m.controller.prefix+"trip").Val(),
			)
			require.Zero(t, m.controller.Client.Exists(ctx, m.controller.Guard.PermitKey()).Val())
		})
	}
}

func TestIncidentAdminFlagDoesNotGrantTargetManagementAndAbortNeedsNoSigner(t *testing.T) {
	t.Setenv("FEISHU_APPROVED_SYNC_LANE_ENABLED", "1")
	f, m, _, _ := prepareIncidentLifecycleTest(t)
	viewer := context.WithValue(f.userContext(f.viewer), types.SystemAdminContextKey, true)
	_, err := m.PlanIncidentAck(viewer, f.source.ID, f.viewer.ID)
	require.Error(t, err)
	owner := context.WithValue(f.userContext(f.owner), types.SystemAdminContextKey, true)
	m.key = nil // Test an unavailable verification key; stop-only abort still works.
	require.NoError(t, m.AbortIncidentCanary(owner, f.source.ID, f.owner.ID))
	require.Zero(t, m.controller.Client.Exists(owner, m.controller.Guard.PermitKey()).Val())
	require.Equal(t, "feishu_emergency_stop", m.controller.Client.Get(owner, "asynq:{approved_sync}:paused").Val())
	require.Zero(t, m.controller.Client.Exists(owner, "asynq:{sync}:paused").Val())
}
