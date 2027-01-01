package feishusynccontrol

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func signedRetryFixture(t *testing.T) (*RecoveryManager, systemServiceState, *systemServiceReceipt) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader) // Test-only key, never production configuration.
	require.NoError(t, err)
	m := &RecoveryManager{key: public, keyID: RecoveryVerificationKeyID(public), system: &automaticService{}}
	source := uuid.NewString()
	state := systemServiceState{
		Version: 1, Namespace: "feishu:safety:{isolated}:", Epoch: uuid.NewString(),
		RuntimeSHA: strings.Repeat("a", 40), WorkerID: "isolated-worker", WorkerValue: "isolated-incarnation",
		MembershipRevision: "7", ConsumerServerID: uuid.NewString(), GuardFingerprint: strings.Repeat("b", 64),
		Phase: "canary", ManualCanaryLocked: true, HoldAfterCanary: true, CanarySourceID: source,
		AllowedSourceIDs: []string{source},
	}
	target := &ApprovedFailedDocumentRetry{
		SourceResourceIDSHA256: digestBytes("selected-root"),
		ExternalIDSHA256:       digestBytes("failed-object"), ExpectedFailureCode: "feishu_document_permission_denied",
		ExpectedSourceVersion: "1782353621", ExpectedAttempts: 1,
	}
	now := time.Now().UnixMilli()
	plan := IncidentAckPlan{
		Version: 1, PlanID: uuid.NewString(), Epoch: state.Epoch,
		ActorID: uuid.NewString(), ApprovalKeyID: m.keyID, Namespace: state.Namespace, SourceID: source,
		ConfigSHA256: strings.Repeat("c", 64), RuntimeSHA: state.RuntimeSHA, WorkerID: state.WorkerID,
		WorkerValue: state.WorkerValue, MembershipRevision: state.MembershipRevision,
		ConsumerServerID: state.ConsumerServerID, GuardFingerprint: state.GuardFingerprint,
		OriginalTrip: "feishu_request_permit_unconfirmed", OriginalTripAuditID: "1797847640911-0",
		AcceptUnknownRootCause: true, HoldAfterCanary: true, AllowedSourceIDs: []string{source},
		ApprovedDocumentRetry: target, CreatedMS: now, ExpiresMS: now + 300000,
	}
	digest, err := RecoveryDigest(plan)
	require.NoError(t, err)
	approval := AutomaticIncidentApproval{
		Version: 1, Domain: "feishu_automatic_incident_ack_v1",
		KeyID: m.keyID, ActorID: plan.ActorID, PlanSHA256: digest, Reference: "isolated-test",
		EvidenceSHA256: strings.Repeat("d", 64), ExpiresMS: plan.ExpiresMS,
	}
	canonical, err := recoveryCanonical(approval)
	require.NoError(t, err)
	approval.Signature = hex.EncodeToString(ed25519.Sign(private, canonical))
	auth, err := json.Marshal(incidentManualAuthorization{Plan: plan, Approval: approval})
	require.NoError(t, err)
	receipt := &systemServiceReceipt{
		Epoch: state.Epoch, ManualApprovalJSON: string(auth),
		AllowedSourceIDs: []string{source}, ApprovedDocumentRetry: target,
		OriginalTrip: plan.OriginalTrip, OriginalTripAuditID: plan.OriginalTripAuditID,
	}
	return m, state, receipt
}

func TestApprovedRetrySignatureAndExactFiveFieldBinding(t *testing.T) {
	m, state, receipt := signedRetryFixture(t)
	_, err := m.verifiedIncidentAuthorization(receipt, state)
	require.NoError(t, err)
	target := *receipt.ApprovedDocumentRetry
	require.True(
		t, target.matches("selected-root", "failed-object", "feishu_document_permission_denied", "1782353621", 1),
	)
	for _, values := range []struct {
		resource, external, code, version string
		attempts                          int
	}{
		{"other-root", "failed-object", "feishu_document_permission_denied", "1782353621", 1},
		{"selected-root", "other-object", "feishu_document_permission_denied", "1782353621", 1},
		{"selected-root", "failed-object", "feishu_document_not_found", "1782353621", 1},
		{"selected-root", "failed-object", "feishu_document_permission_denied", "1782353622", 1},
		{"selected-root", "failed-object", "feishu_document_permission_denied", "1782353621", 2},
	} {
		require.False(t, target.matches(values.resource, values.external, values.code, values.version, values.attempts))
	}
}

func TestApprovedRetryRejectsCrossDomainTamperAndIdentityDrift(t *testing.T) {
	for _, fault := range []string{
		"signature", "domain", "source", "epoch", "runtime", "worker", "guard", "hold", "scope", "key",
	} {
		t.Run(fault, func(t *testing.T) {
			m, state, receipt := signedRetryFixture(t)
			var auth incidentManualAuthorization
			require.NoError(t, json.Unmarshal([]byte(receipt.ManualApprovalJSON), &auth))
			switch fault {
			case "signature":
				auth.Approval.Signature = strings.Repeat("0", 128)
			case "domain":
				auth.Approval.Domain = "feishu_automatic_scoped_promote_v1"
			case "source":
				auth.Plan.SourceID = uuid.NewString()
			case "epoch":
				state.Epoch = uuid.NewString()
			case "runtime":
				state.RuntimeSHA = strings.Repeat("e", 40)
			case "worker":
				state.WorkerValue = "different-incarnation"
			case "guard":
				state.GuardFingerprint = strings.Repeat("f", 64)
			case "hold":
				state.HoldAfterCanary = false
			case "scope":
				state.AllowedSourceIDs = append(state.AllowedSourceIDs, uuid.NewString())
			case "key":
				m.key = nil
			}
			raw, err := json.Marshal(auth)
			require.NoError(t, err)
			receipt.ManualApprovalJSON = string(raw)
			_, err = m.verifiedIncidentAuthorization(receipt, state)
			require.Error(t, err)
		})
	}
}
