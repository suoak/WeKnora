package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/testutil/syncdb"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
)

type assetIndexTaskOwnership struct{ calls int }

func (s *assetIndexTaskOwnership) StoreOwnedBy(ctx context.Context, _ string, tenant uint64) (bool, error) {
	s.calls++
	if actual, ok := types.TenantIDFromContext(ctx); !ok || actual != tenant {
		return false, types.ErrAssetTaskSuperseded
	}
	// Stop before external IO; reaching this existing store policy proves that
	// valid current work passed the real repository's generation admission.
	return false, nil
}

func TestAssetIndexDeleteAdmitsOnlyPersistedCurrentOwnersBeforeEngine(t *testing.T) {
	for _, name := range []string{"legacy", "restored_stale", "cross_tenant", "current", "current_zero"} {
		t.Run(name, func(t *testing.T) {
			db := syncdb.Open(t, "sqlite")
			for _, statement := range []string{
				`CREATE TABLE knowledges(id text,tenant_id bigint,knowledge_base_id text,
metadata text,deleted_at timestamp)`,
				`CREATE TABLE knowledge_asset_lifecycles(tenant_id bigint,knowledge_id text,state text,version bigint)`,
				`INSERT INTO knowledges VALUES('doc',1,'kb','{}',NULL)`,
			} {
				require.NoError(t, db.Exec(statement).Error)
			}
			if name != "current_zero" {
				require.NoError(t, db.Exec("INSERT INTO knowledge_asset_lifecycles VALUES(1,'doc','active',2)").Error)
			}
			guarded, err := types.EnableAssetLifecycleGuards(db)
			require.NoError(t, err)
			store := "synthetic-store"
			payload := types.IndexDeletePayload{
				TenantID: 1, KnowledgeBaseID: "kb", ChunkIDs: []string{"chunk"}, VectorStoreID: &store,
			}
			if name != "legacy" {
				proof := types.AssetTaskResource{TenantID: 1, KBID: "kb", ChunkIDs: []string{"chunk"}}
				if name == "current" {
					proof.Version = 2
				}
				if name == "cross_tenant" {
					proof.TenantID = 2
				}
				payload.Resources = map[string]types.AssetTaskResource{"doc": proof}
			}
			encoded, err := json.Marshal(payload)
			require.NoError(t, err)
			ownership := &assetIndexTaskOwnership{}
			svc := &knowledgeTagService{knowledgeRepo: repository.NewKnowledgeRepository(guarded), ownership: ownership}
			err = svc.ProcessIndexDelete(context.Background(), asynq.NewTask(types.TypeIndexDelete, encoded))
			if name == "current" || name == "current_zero" {
				require.ErrorIs(t, err, asynq.SkipRetry, "current work reaches the existing store policy")
				require.Equal(t, 1, ownership.calls)
			} else {
				require.NoError(t, err)
				require.Zero(t, ownership.calls, "stale and ownerless deliveries cannot reach any engine")
			}
		})
	}
}

func TestAssetReparseSecondInvalidItemPreservesFirstContent(t *testing.T) {
	f := newDocumentWriteFixture(t)
	require.NoError(t, f.db.Model(&types.Knowledge{}).Where("id=?", "doc").Updates(map[string]any{
		"type": "file", "file_name": "retained.txt", "file_path": "retained.txt",
		"parse_status": types.ParseStatusCompleted,
	}).Error)
	first, err := f.repo.GetKnowledgeByID(f.ctx, 7, "doc")
	require.NoError(t, err)
	require.NoError(t, f.svc.preflightReparseEngine(f.ctx, first, ResolveProcessConfig(f.kbs.values["kb"], nil)),
		"the first item must have a usable parser and reach cleanup if submitted")
	second := &types.Knowledge{
		ID: "second", TenantID: 7, KnowledgeBaseID: "kb",
		Type: "file", FilePath: "second.txt", FileName: "second.txt", ParseStatus: types.ParseStatusCompleted,
	}
	require.NoError(t, setTransferState(second, knowledgeTransferState{
		Operation: access.KBTransferMove, Phase: "moving",
	}))
	require.NoError(t, f.db.Create(second).Error)
	f.repo.writes = 0
	payload := types.KnowledgeListReparsePayload{
		TenantID: 7, KnowledgeBaseID: "kb", KnowledgeIDs: []string{"doc", "second"},
		Initiator: types.TaskInitiatorFromContext(f.ctx),
	}
	encoded, err := json.Marshal(payload)
	require.NoError(t, err)
	err = f.svc.ProcessKnowledgeListReparse(f.ctx, asynq.NewTask(types.TypeKnowledgeListReparse, encoded))
	require.ErrorIs(t, err, asynq.SkipRetry)
	require.Zero(t, f.repo.writes)
	require.Zero(t, f.chunkRepo.writes)
	require.Zero(t, f.graph.calls)
	require.Empty(t, f.tenants.adjustments)
	var content string
	require.NoError(t, f.db.Raw("SELECT content FROM chunks WHERE id='chunk' AND deleted_at IS NULL").
		Scan(&content).Error)
	require.Equal(t, "original", content)
}
