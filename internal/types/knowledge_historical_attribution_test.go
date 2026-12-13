package types_test

import (
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestKnowledgeIngestionHistoricalSupplementRequiresExplicitInferredRole(t *testing.T) {
	valid := types.KnowledgeHistoricalAttribution{
		TenantID: 1, KnowledgeID: "doc", UserID: "person", Role: "historical_owner",
		Basis: "kb_creator_record", OriginKnowledgeBaseID: "original", Inferred: true,
		BatchID: "reviewed-batch", RecordedAt: time.Now().UTC(),
	}
	require.True(t, valid.ValidFor(1))
	require.False(t, valid.ValidFor(2))
	for _, mutate := range []func(*types.KnowledgeHistoricalAttribution){
		func(v *types.KnowledgeHistoricalAttribution) { v.Role = "submitter" },
		func(v *types.KnowledgeHistoricalAttribution) { v.Inferred = false },
		func(v *types.KnowledgeHistoricalAttribution) { v.UserID = "system-1" },
		func(v *types.KnowledgeHistoricalAttribution) { v.Basis = "client_metadata" },
		func(v *types.KnowledgeHistoricalAttribution) { v.Basis = "kb_creation_audit" },
	} {
		value := valid
		mutate(&value)
		require.False(t, value.ValidFor(1))
	}
}
