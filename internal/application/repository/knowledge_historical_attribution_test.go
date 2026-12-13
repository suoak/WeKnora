package repository_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestKnowledgeIngestionClientCannotCreateHistoricalAttribution(t *testing.T) {
	f := fixture.New(t)
	var doc types.Knowledge
	require.NoError(t, json.Unmarshal([]byte(`{"id":"client-history","tenant_id":99,"knowledge_base_id":"public-kb",
 "historical_attribution":{"user_id":"B"},"metadata":{"historical_owner":{"user_id":"B"}},
 "ingestion":{"historical_owner":{"kind":"user","user_id":"B","name":"Forged"}}}`), &doc))
	require.NoError(t, f.DB.Create(&doc).Error)
	reader := repository.NewKnowledgeRepository(f.DB).(interface {
		ReadKnowledgeIngestions(context.Context, uint64, string, []string) (map[string]*types.KnowledgeIngestion, error)
	})
	rows, err := reader.ReadKnowledgeIngestions(context.Background(), 99, "public-kb", []string{doc.ID})
	require.NoError(t, err)
	require.Nil(t, rows[doc.ID].HistoricalOwner)
	require.Nil(t, rows[doc.ID].HistoricalAttribution)
	var count int64
	require.NoError(t, f.DB.Model(&types.KnowledgeHistoricalAttribution{}).Count(&count).Error)
	require.Zero(t, count)
}

func TestKnowledgeIngestionHistoricalOwnerIsNotSubmitterAndSurvivesMove(t *testing.T) {
	f := fixture.New(t)
	var original types.Knowledge
	require.NoError(t, f.DB.First(&original, "id=?", "public-doc").Error)
	h := &types.KnowledgeHistoricalAttribution{
		TenantID: 99, KnowledgeID: original.ID, UserID: "B", Role: "historical_owner",
		Basis: "kb_creation_audit", OriginKnowledgeBaseID: "public-kb", Inferred: true,
		BatchID: "synthetic-reviewed-batch", RecordedAt: time.Now().UTC(), SourceAuditIDs: []uint64{1},
	}
	require.NoError(t, f.DB.Create(h).Error)
	reader := repository.NewKnowledgeRepository(f.DB).(interface {
		ReadKnowledgeIngestions(context.Context, uint64, string, []string) (map[string]*types.KnowledgeIngestion, error)
		ReadKnowledgeSubmitters(context.Context, uint64, string, []string) (map[string]*types.KnowledgeSubmitter, error)
	})
	rows, err := reader.ReadKnowledgeIngestions(context.Background(), 99, "public-kb", []string{original.ID})
	require.NoError(t, err)
	require.Equal(t, "B", rows[original.ID].HistoricalOwner.UserID)
	require.True(t, rows[original.ID].HistoricalAttribution.Inferred)
	require.Nil(t, rows[original.ID].Initiator)
	people, err := reader.ReadKnowledgeSubmitters(context.Background(), 99, "public-kb", []string{original.ID})
	require.NoError(t, err)
	require.Nil(t, people[original.ID], "ownership supplements never become verified submissions")
	var after types.Knowledge
	require.NoError(t, f.DB.First(&after, "id=?", original.ID).Error)
	require.Equal(t, original, after, "sidecar write and reads leave every knowledge field unchanged")
	require.NoError(t, f.DB.Model(&types.Knowledge{}).Where("id=?", original.ID).
		Update("knowledge_base_id", "private-kb").Error)
	rows, err = reader.ReadKnowledgeIngestions(context.Background(), 99, "private-kb", []string{original.ID})
	require.NoError(t, err)
	require.Equal(t, "public-kb", rows[original.ID].HistoricalAttribution.OriginKnowledgeBaseID)
	require.Equal(t, "B", rows[original.ID].HistoricalOwner.UserID)
	denied, err := reader.ReadKnowledgeIngestions(context.Background(), 99, "public-kb", []string{original.ID})
	require.NoError(t, err)
	require.Empty(t, denied)
	denied, err = reader.ReadKnowledgeIngestions(context.Background(), 1, "private-kb", []string{original.ID})
	require.NoError(t, err)
	require.Empty(t, denied)
}

func TestKnowledgeIngestionHistoricalOwnerRejectsForeignDeletedAndSyntheticPeople(t *testing.T) {
	for _, person := range []string{"A", "deleted-person", "system-99"} {
		t.Run(person, func(t *testing.T) {
			f := fixture.New(t)
			if person != "A" {
				require.NoError(t, f.DB.Exec(`INSERT INTO users
 (id,username,email,password_hash,tenant_id) VALUES(?,? ,?,'synthetic',99)`,
					person, person, person+"@example.invalid").Error)
			}
			if person == "deleted-person" {
				require.NoError(t, f.DB.Exec("UPDATE users SET deleted_at=CURRENT_TIMESTAMP WHERE id=?", person).Error)
			}
			require.NoError(t, f.DB.Create(&types.KnowledgeHistoricalAttribution{
				TenantID: 99, KnowledgeID: "public-doc", UserID: person, Role: "historical_owner",
				Basis: "kb_creator_record", OriginKnowledgeBaseID: "public-kb", Inferred: true,
				BatchID: "synthetic-reviewed-batch", RecordedAt: time.Now().UTC(),
			}).Error)
			reader := repository.NewKnowledgeRepository(f.DB).(interface {
				ReadKnowledgeIngestions(
					context.Context, uint64, string, []string,
				) (map[string]*types.KnowledgeIngestion, error)
			})
			rows, err := reader.ReadKnowledgeIngestions(context.Background(), 99, "public-kb", []string{"public-doc"})
			require.NoError(t, err)
			require.Nil(t, rows["public-doc"].HistoricalOwner)
			require.Nil(t, rows["public-doc"].HistoricalAttribution)
		})
	}
}
