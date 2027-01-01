package feishusynccontrol

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/feishusafety"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Queue-only fixture scaffolding. Actual plan/ack/promote tests below exercise
// the HTTP-independent production lifecycle rather than installing these rows.
func seedQueueManualAuthorization(t *testing.T, s *automaticService,
	receipt *systemServiceReceipt, state systemServiceState,
) {
	t.Helper()
	if !state.ManualCanaryLocked {
		return
	}
	m := s.c.steadyManager
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	require.NoError(t, m.ConfigureAutomaticIncidentKey(public))
	var ds types.DataSource
	require.NoError(t, s.db.First(&ds, "id=?", state.CanarySourceID).Error)
	config, err := feishusafety.SourceConfigFingerprint(ds.ID, ds.KnowledgeBaseID,
		ds.Type, ds.LegacyAccessState, ds.TenantID, ds.Config)
	require.NoError(t, err)
	now := time.Now().UnixMilli()
	plan := IncidentAckPlan{
		Version: 1, PlanID: uuid.NewString(), Epoch: state.Epoch, ActorID: uuid.NewString(),
		ApprovalKeyID: m.keyID, Namespace: state.Namespace, SourceID: state.CanarySourceID,
		ConfigSHA256: config, RuntimeSHA: state.RuntimeSHA, WorkerID: state.WorkerID,
		WorkerValue: state.WorkerValue, MembershipRevision: state.MembershipRevision,
		ConsumerServerID: state.ConsumerServerID, GuardFingerprint: state.GuardFingerprint,
		OriginalTrip: receipt.OriginalTrip, OriginalTripAuditID: receipt.OriginalTripAuditID,
		AcceptUnknownRootCause: true, HoldAfterCanary: true,
		AllowedSourceIDs:         append([]string(nil), state.AllowedSourceIDs...),
		PriorPolicyReceiptSHA256: digestBytes(""), CreatedMS: now,
		ExpiresMS: now + incidentApprovalWindowMS,
	}
	digest, err := RecoveryDigest(plan)
	require.NoError(t, err)
	approval := incidentApprovalForTest(t, private, m, plan,
		"feishu_automatic_incident_ack_v1", digest)
	// Assert the independently established canonical convention is used here.
	unsigned := approval
	unsigned.Signature = ""
	canonical, err := recoveryCanonical(unsigned)
	require.NoError(t, err)
	require.Equal(t, hex.EncodeToString(ed25519.Sign(private, canonical)), approval.Signature)
	auth, err := json.Marshal(incidentManualAuthorization{Plan: plan, Approval: approval})
	require.NoError(t, err)
	receipt.ManualApprovalJSON = string(auth)
	receipt.IncidentOperation = "incident_ack"
	receipt.CreatedMS = now
}
