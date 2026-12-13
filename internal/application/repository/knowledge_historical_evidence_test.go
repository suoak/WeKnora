package repository_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestKnowledgeIngestionHistoricalEvidencePreservesAffiliationWithoutMembership(t *testing.T) {
	for _, kind := range []string{"user", "test_account"} {
		t.Run(kind, func(t *testing.T) {
			f := fixture.New(t)
			var original types.Knowledge
			require.NoError(t, f.DB.First(&original, "id=?", "public-doc").Error)
			h := &types.KnowledgeHistoricalAttribution{
				TenantID: 99, KnowledgeID: original.ID, UserID: "A", Role: "historical_owner",
				Basis: "kb_creation_audit", OriginKnowledgeBaseID: "public-kb", Inferred: true,
				BatchID: "reviewed-historical-batch", RecordedAt: time.Now(), SourceAuditIDs: []uint64{7001},
			}
			require.NoError(t, f.DB.Create(h).Error)
			audit := types.AuditLog{
				ID: 7001, TenantID: 99, ActorUserID: "A", Action: types.AuditActionKBCreated,
				ScopeType: "knowledge_base", ScopeID: "public-kb", TargetType: "knowledge_base",
				TargetID: "public-kb", Outcome: types.AuditOutcomeSuccess,
				CreatedAt: original.CreatedAt.Add(-time.Hour),
			}
			encoded, err := json.Marshal(audit)
			require.NoError(t, err)
			e := &types.KnowledgeHistoricalPersonEvidence{
				TenantID: 99, KnowledgeID: original.ID, UserID: "A", OriginKnowledgeBaseID: "public-kb",
				NameSnapshot: "Historical creator", IdentityKind: kind, AuditSnapshot: types.JSON(encoded),
				AuditRecordSHA256: strings.Repeat("a", 64), RecordedAt: time.Now(),
			}
			require.NoError(t, f.DB.Create(e).Error)
			reader := repository.NewKnowledgeRepository(f.DB).(interface {
				ReadKnowledgeIngestions(
					context.Context, uint64, string, []string,
				) (map[string]*types.KnowledgeIngestion, error)
				ReadKnowledgeSubmitters(
					context.Context, uint64, string, []string,
				) (map[string]*types.KnowledgeSubmitter, error)
			})
			// A belongs to tenant 1, not 99. Never read their current foreign profile.
			require.NoError(t, f.DB.Model(&types.User{}).Where("id='A'").
				Update("username", "Foreign private profile name").Error)
			rows, err := reader.ReadKnowledgeIngestions(context.Background(), 99, "public-kb", []string{original.ID})
			require.NoError(t, err)
			require.Equal(t, "Historical creator", rows[original.ID].HistoricalOwner.Name)
			require.Equal(t, kind, rows[original.ID].HistoricalOwner.Kind)
			require.Nil(t, rows[original.ID].Initiator)
			submitters, err := reader.ReadKnowledgeSubmitters(
				context.Background(), 99, "public-kb", []string{original.ID})
			require.NoError(t, err)
			require.Nil(t, submitters[original.ID])
			var memberships int64
			require.NoError(t, f.DB.Table("tenant_members").
				Where("tenant_id=99 AND user_id='A'").Count(&memberships).Error)
			require.Zero(t, memberships)
			var after types.Knowledge
			require.NoError(t, f.DB.First(&after, "id=?", original.ID).Error)
			require.Equal(t, original, after)
			denied, err := reader.ReadKnowledgeIngestions(context.Background(), 1, "public-kb", []string{original.ID})
			require.NoError(t, err)
			require.Empty(t, denied)
			// Historical identity remains reproducible after live audit retention.
			require.NoError(t, f.DB.Delete(&types.AuditLog{}, "id=?", audit.ID).Error)
			rows, err = reader.ReadKnowledgeIngestions(context.Background(), 99, "public-kb", []string{original.ID})
			require.NoError(t, err)
			require.NotNil(t, rows[original.ID].HistoricalOwner)
			// Account deletion still suppresses historical name disclosure.
			require.NoError(t, f.DB.Delete(&types.User{}, "id='A'").Error)
			rows, err = reader.ReadKnowledgeIngestions(context.Background(), 99, "public-kb", []string{original.ID})
			require.NoError(t, err)
			require.Nil(t, rows[original.ID].HistoricalOwner)
		})
	}
}
