package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/journal"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestAssetBusinessSourceRevisionUsesDurableReceiptAndRetainsOriginal(t *testing.T) {
	s, ctx, _, physical, original := assetBusinessFixture(t)
	ds := &types.DataSource{
		ID: "asset-source", TenantID: 1, KnowledgeBaseID: original.KnowledgeBaseID,
		Name: "Synthetic GitLab", Type: "gitlab", Status: "active", Config: types.JSON(`{}`),
	}
	require.NoError(t, s.db.Create(ds).Error)
	priorMeta, err := json.Marshal(map[string]string{"datasource_id": ds.ID, "external_id": "stable-source-document"})
	require.NoError(t, err)
	require.NoError(t, s.db.Model(&types.Knowledge{}).Where("id=?", original.ID).
		Update("metadata", types.JSON(priorMeta)).Error)
	receipt := &types.OrdinarySinkReceipt{
		TenantID: 1, KnowledgeBaseID: original.KnowledgeBaseID, DataSourceID: ds.ID,
		ExternalID: "stable-source-document", KnowledgeID: "source-new", PreviousID: original.ID,
	}
	candidateMeta, err := json.Marshal(map[string]string{
		"datasource_id": ds.ID, "sink_external_id": receipt.ExternalID,
		"sink_previous_id": original.ID, "sink_protocol": "ordinary-v1",
	})
	require.NoError(t, err)
	candidate := &types.Knowledge{
		ID: receipt.KnowledgeID, TenantID: 1, KnowledgeBaseID: original.KnowledgeBaseID,
		Type: "file", Title: "New source revision", FileHash: "new-source-revision",
		ParseStatus:  types.ParseStatusCompleted,
		EnableStatus: "enabled", Channel: "gitlab", Metadata: types.JSON(candidateMeta),
	}
	require.NoError(t, s.db.Create(candidate).Error)
	intent := types.KnowledgeDispatch{Revision: candidate.FileHash, Task: types.DocumentProcessPayload{
		TenantID: 1, KnowledgeBaseID: original.KnowledgeBaseID, KnowledgeID: candidate.ID,
	}}
	payload, err := json.Marshal(intent)
	require.NoError(t, err)
	require.NoError(t, s.db.Create(&types.TaskPendingOp{
		TenantID: 1, Scope: types.KnowledgeDispatchScope,
		ScopeID: candidate.ID, TaskType: types.TypeDocumentProcess, Payload: payload, Op: "completed",
	}).Error)
	serialized, err := json.Marshal(receipt)
	require.NoError(t, err)
	keyInput, err := json.Marshal([]string{"1", receipt.KnowledgeBaseID, ds.ID, receipt.ExternalID})
	require.NoError(t, err)
	require.NoError(t, s.db.Create(&types.TaskPendingOp{
		TenantID: 1, TaskType: "source_accept", Scope: "ordinary_sink", ScopeID: ds.ID, Op: "accepted",
		DedupKey: uuid.NewSHA1(uuid.NameSpaceURL, keyInput).String(), Payload: serialized,
	}).Error)
	// A source update is not an employee delete and must work for core KBs.
	policy, err := json.Marshal(assetlifecycle.DefaultPolicy())
	require.NoError(t, err)
	require.NoError(t, s.db.Exec(`INSERT INTO knowledge_asset_policies
(tenant_id,knowledge_base_id,settings,core_protected) VALUES(1,?,?,TRUE)`,
		original.KnowledgeBaseID, string(policy)).Error)
	knowledge := &knowledgeService{assets: s, repo: repository.NewKnowledgeRepository(s.db)}
	handled, err := knowledge.RetainOrdinarySinkRevision(ctx, receipt)
	require.True(t, handled)
	require.NoError(t, err)
	var lifecycle journal.Record
	require.NoError(t, s.db.Where("tenant_id=1 AND knowledge_id=?", original.ID).Take(&lifecycle).Error)
	require.Equal(t, assetlifecycle.Archived, lifecycle.State)
	var fence types.TaskPendingOp
	require.NoError(t, s.db.Where("task_type=? AND scope_id=?", assetCancellationTask, original.ID).Take(&fence).Error)
	require.Equal(t, "verify_task_fence", fence.Op)
	require.NoError(t, drainAssetTaskCancellations(ctx, s.db, nil, nil))
	require.NoError(t, s.db.First(&fence, fence.ID).Error)
	require.Equal(t, "task_fence_confirmed", fence.Op)
	var count int64
	require.NoError(t, s.db.Raw("SELECT COUNT(*) FROM knowledges WHERE id=?", original.ID).Scan(&count).Error)
	require.EqualValues(t, 1, count, "retirement preserves the original row")
	resource, err := NewResourceCatalog(repository.NewResourceRepository(s.db)).Resolve(ctx, original.FilePath)
	require.NoError(t, err)
	reader, err := physical.GetFile(ctx, resource.PhysicalPath)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.NoError(t, s.db.Table("knowledge_sync_suppressions").Count(&count).Error)
	require.Zero(t, count, "normal replacement must not suppress future source updates")
	handled, err = knowledge.RetainOrdinarySinkRevision(ctx, receipt)
	require.True(t, handled)
	require.NoError(t, err, "restart retry consumes the same retained revision")
	forged := *receipt
	forged.PreviousID = "unrelated"
	_, err = knowledge.RetainOrdinarySinkRevision(ctx, &forged)
	require.Error(t, err)
	// An external request cannot manufacture the private maintenance capability.
	forgedContext := types.WithPrincipal(types.WithCaller(context.Background(), types.Caller{TenantID: 1}),
		types.Principal{Type: types.PrincipalAPIPlatform, ID: "source:" + ds.ID})
	_, err = access.NewResourceAuthorizer(s.access).AuthorizeBatch(forgedContext, types.ResourceArchive,
		[]access.ResourceRef{{TenantID: 1, KBID: original.KnowledgeBaseID, KnowledgeID: candidate.ID}})
	require.ErrorIs(t, err, access.ErrUnauthorized)
}
