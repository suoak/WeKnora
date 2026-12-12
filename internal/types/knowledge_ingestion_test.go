package types

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestKnowledgeIngestionSeparatesScheduleFromPeople(t *testing.T) {
	for _, trigger := range []string{"manual", "schedule", "system"} {
		t.Run(trigger, func(t *testing.T) {
			ctx := WithKnowledgeIngestion(context.Background(), KnowledgeIngestionRecord{
				TenantID: 7, KnowledgeBaseID: "kb", Method: "datasource_sync", Trigger: trigger,
				InitiatorUserID: "real-user", OwnerUserID: "owner", DataSourceID: "source",
				SyncLogID: "run", TaskID: "task",
			})
			k := &Knowledge{TenantID: 7, KnowledgeBaseID: "kb", Metadata: JSON(`{"submitter":{"user_id":"forged"}}`)}
			require.NoError(t, k.BeforeCreate(&gorm.DB{Statement: &gorm.Statement{Context: ctx}}))
			require.Equal(t, "source", k.IngestionRecord.DataSourceID)
			require.Equal(t, "run", k.IngestionRecord.SyncLogID)
			require.Equal(t, "owner", k.IngestionRecord.OwnerUserID)
			if trigger == "schedule" {
				require.Empty(t, k.IngestionRecord.InitiatorUserID)
			} else {
				require.Equal(t, "real-user", k.IngestionRecord.InitiatorUserID)
			}
			bytes, err := json.Marshal(k)
			require.NoError(t, err)
			require.NotContains(t, string(bytes), "ingestion_record", "stored provenance is not directly exposed")
			metadata, err := k.Metadata.Map()
			require.NoError(t, err)
			require.NotContains(t, metadata, "submitter")
		})
	}
}

func TestKnowledgeIngestionRejectsScopeAndUntrustedIdentity(t *testing.T) {
	for _, tc := range []struct {
		tenant uint64
		kb     string
	}{{8, "kb"}, {7, "foreign"}} {
		ctx := WithKnowledgeIngestion(
			context.Background(),
			KnowledgeIngestionRecord{TenantID: tc.tenant, KnowledgeBaseID: tc.kb},
		)
		k := &Knowledge{TenantID: 7, KnowledgeBaseID: "kb"}
		require.Error(t, k.BeforeCreate(&gorm.DB{Statement: &gorm.Statement{Context: ctx}}))
	}
	ctx := context.WithValue(context.Background(), UserIDContextKey, "compatibility-employee")
	ctx = WithTenantAPIKeyScope(ctx, TenantAPIKeyScope{KeyID: 9, Name: "tenant key", ScopeType: APIKeyScopeTenant})
	i := TaskInitiatorFromContext(ctx)
	require.Empty(t, i.UserID)
	require.Equal(t, uint64(9), i.APIKeyID)
	k := &Knowledge{TenantID: 7, KnowledgeBaseID: "kb"}
	require.NoError(t, k.BeforeCreate(&gorm.DB{Statement: &gorm.Statement{Context: ctx}}))
	require.Equal(t, "api_mcp", k.IngestionRecord.Method)
	require.Empty(t, k.IngestionRecord.InitiatorUserID)
	ds := &DataSource{OwnerUserID: "forged"}
	require.NoError(t, ds.BeforeCreate(&gorm.DB{Statement: &gorm.Statement{Context: ctx}}))
	require.Empty(t, ds.OwnerUserID)
	log := &SyncLog{Trigger: "schedule", InitiatorUserID: "forged"}
	require.NoError(t, log.BeforeCreate(&gorm.DB{Statement: &gorm.Statement{Context: ctx}}))
	require.Empty(t, log.InitiatorUserID)
}

func TestKnowledgeIngestionRefreshKeepsOriginalAndCurrentBatchSeparate(t *testing.T) {
	original := &KnowledgeIngestionRecord{
		TenantID: 7, KnowledgeBaseID: "original-kb", Method: "datasource_sync", Trigger: "manual",
		InitiatorUserID: "original-user", DataSourceID: "source", SyncLogID: "first-batch",
	}
	ctx := WithKnowledgeIngestion(context.Background(), KnowledgeIngestionRecord{
		TenantID: 7, KnowledgeBaseID: "target-kb", Method: "datasource_sync", Trigger: "schedule",
		InitiatorUserID: "must-not-be-a-scheduler-person", DataSourceID: "source", SyncLogID: "new-batch",
	})
	k := &Knowledge{TenantID: 7, KnowledgeBaseID: "target-kb"}
	require.NoError(t, k.RefreshIngestion(ctx, original))
	require.Equal(t, "original-user", k.IngestionRecord.InitiatorUserID)
	require.Equal(t, "first-batch", k.IngestionRecord.SyncLogID)
	require.Equal(t, "original-kb", k.IngestionRecord.KnowledgeBaseID)
	require.Equal(t, "new-batch", k.IngestionRecord.Latest.SyncLogID)
	require.Empty(t, k.IngestionRecord.Latest.InitiatorUserID)
	require.Nil(t, original.Latest, "refresh must not mutate the original snapshot")
	require.NoError(t, k.RefreshIngestion(ctx, nil))
	require.True(t, k.IngestionRecord.LegacyOrigin)
	require.Empty(t, k.IngestionRecord.InitiatorUserID, "a new sync cannot invent a historical creator")
}
