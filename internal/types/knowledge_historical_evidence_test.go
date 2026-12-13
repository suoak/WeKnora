package types_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestKnowledgeIngestionHistoricalEvidenceRequiresExactScopeAndAuthenticatedCreation(t *testing.T) {
	now := time.Now().UTC()
	h := &types.KnowledgeHistoricalAttribution{
		TenantID: 99, KnowledgeID: "doc", UserID: "former", Role: "historical_owner", Basis: "kb_creation_audit",
		OriginKnowledgeBaseID: "original-kb", Inferred: true, BatchID: "batch", RecordedAt: now,
		SourceAuditIDs: []uint64{7},
	}
	a := types.AuditLog{
		ID: 7, TenantID: 99, ActorUserID: "former", Action: types.AuditActionKBCreated,
		ScopeType: "knowledge_base", ScopeID: "original-kb", TargetType: "knowledge_base",
		TargetID: "original-kb", Outcome: types.AuditOutcomeSuccess, CreatedAt: now.Add(-time.Hour),
	}
	makeEvidence := func(audit types.AuditLog) types.KnowledgeHistoricalPersonEvidence {
		bytes, err := json.Marshal(audit)
		require.NoError(t, err)
		return types.KnowledgeHistoricalPersonEvidence{
			TenantID: 99, KnowledgeID: "doc", UserID: "former", OriginKnowledgeBaseID: "original-kb",
			NameSnapshot: "Recorded creator", IdentityKind: "user", AuditSnapshot: bytes,
			AuditRecordSHA256: strings.Repeat("a", 64), RecordedAt: now,
		}
	}
	valid := makeEvidence(a)
	require.True(t, valid.ValidFor(h, now))
	for _, mutate := range []func(*types.AuditLog){
		func(a *types.AuditLog) { a.TenantID = 1 },
		func(a *types.AuditLog) { a.ActorUserID = "other" },
		func(a *types.AuditLog) { a.ScopeID = "foreign-kb" },
		func(a *types.AuditLog) { a.TargetID = "foreign-kb" },
		func(a *types.AuditLog) { a.Action = types.AuditActionKnowledgeCreated },
		func(a *types.AuditLog) { a.Outcome = types.AuditOutcomeDenied },
		func(a *types.AuditLog) { a.ID = 8 },
		func(a *types.AuditLog) { a.CreatedAt = now.Add(time.Hour) },
		func(a *types.AuditLog) { a.Details = types.JSON(`{"api_key_id":"5"}`) },
		func(a *types.AuditLog) { a.Details = types.JSON(`{"api_key_name":"compatibility"}`) },
	} {
		changed := a
		mutate(&changed)
		e := makeEvidence(changed)
		require.False(t, e.ValidFor(h, now))
	}
	wrong := valid
	wrong.KnowledgeID = "another-doc"
	require.False(t, wrong.ValidFor(h, now))
	wrong = valid
	wrong.NameSnapshot = " "
	require.False(t, wrong.ValidFor(h, now))
}
