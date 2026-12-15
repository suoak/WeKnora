package service

import (
	"context"
	"encoding/json"
	"testing"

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
