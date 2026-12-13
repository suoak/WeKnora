package service

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestKnowledgeIngestionOrdinaryURLRetainsCallerAndReservedSource(t *testing.T) {
	f := newSinkRegressionFixture(t, "sqlite")
	f.svc.knowledgeService = &sinkURLFixture{sinkFixtureKS: f.ks}
	f.ds.Name = "Trusted source"
	f.ds.OwnerUserID = "owner"
	ctx := (types.TaskInitiator{UserID: "manual-caller", APIKeyID: 8, APIKeyName: "personal MCP"}).Apply(f.ctx)
	ctx = withKBActivityTask(ctx, "sync-task", "manual")
	item := &types.FetchedItem{
		ExternalID: "url:1", URL: "https://example.invalid/doc", FileName: "doc.html",
		Metadata: map[string]string{
			"datasource_id": "forged-source",
			"external_id":   "forged-item",
			"submitter":     "forged-person",
		},
	}
	_, err := f.svc.ingestItem(ctx, f.ds, item, nil)
	require.NoError(t, err)
	receipt := sinkReceipt(t, f)
	k, err := f.ks.repo.GetKnowledgeByID(ctx, 7, receipt.KnowledgeID)
	require.NoError(t, err)
	require.Equal(t, f.ds.ID, k.GetMetadata()["datasource_id"])
	require.NotContains(t, k.GetMetadata(), "submitter")
	require.Equal(t, "manual-caller", k.IngestionRecord.InitiatorUserID)
	require.Equal(t, "owner", k.IngestionRecord.OwnerUserID)
	require.Equal(t, "sink-run", k.IngestionRecord.SyncLogID)
	require.Equal(t, "sync-task", k.IngestionRecord.TaskID)
	require.Equal(t, uint64(8), k.IngestionRecord.APIKeyID)
	bad := types.WithSyncExecution(ctx, types.SyncExecution{TenantID: 8, DataSourceID: f.ds.ID, SyncLogID: "foreign"})
	_, err = f.svc.ingestItem(bad, f.ds, item, nil)
	require.ErrorIs(t, err, types.ErrStaleSyncExecution)
}
