package repository

import (
	"context"
	"encoding/json"
	"testing"

	pgretrieve "github.com/Tencent/WeKnora/internal/application/repository/retriever/postgres"
	"github.com/Tencent/WeKnora/internal/testutil/syncdb"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func assetMutationPostgres(t *testing.T) (*gorm.DB, context.Context, types.AssetTaskContext) {
	t.Helper()
	db := syncdb.Open(t, "postgres")
	var database string
	require.NoError(t, db.Raw("SELECT current_database()").Scan(&database).Error)
	require.Equal(t, "weknora_evaluation_dataset_test", database, "refuse business database writes")
	for _, statement := range []string{
		`CREATE TABLE knowledge_bases(id text PRIMARY KEY,tenant_id bigint,deleted_at timestamptz)`,
		`CREATE TABLE knowledges(id text PRIMARY KEY,tenant_id bigint,knowledge_base_id text,
metadata text,deleted_at timestamptz)`,
		`CREATE TABLE knowledge_asset_lifecycles(tenant_id bigint,knowledge_id text,state text,version bigint,
PRIMARY KEY(tenant_id,knowledge_id))`,
		`CREATE TABLE embeddings(id bigserial PRIMARY KEY,created_at timestamptz,updated_at timestamptz,
source_id text NOT NULL,source_type integer NOT NULL,chunk_id text,knowledge_id text,knowledge_base_id text,
tag_id text,content text NOT NULL,dimension integer NOT NULL,embedding public.halfvec,is_enabled boolean,
UNIQUE(source_id,source_type))`,
		`INSERT INTO knowledge_bases(id,tenant_id) VALUES('kb',1),('destination',1),('foreign',2)`,
		`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,metadata)
VALUES('a',1,'kb','{}'),('b',1,'kb','{}'),('foreign',2,'foreign','{}')`,
	} {
		require.NoError(t, db.Exec(statement).Error)
	}
	require.NoError(t, db.AutoMigrate(&types.Chunk{}, &types.TaskPendingOp{}))
	for _, id := range []string{"a", "b"} {
		require.NoError(t, db.Create(&types.Chunk{
			ID: id, TenantID: 1, KnowledgeID: id, KnowledgeBaseID: "kb", Content: "current",
			TagID: "tag", IsEnabled: true, Status: int(types.ChunkStatusStored),
		}).Error)
		require.NoError(t, pgretrieve.NewPostgresRetrieveEngineRepository(db).Save(context.Background(),
			&types.IndexInfo{
				SourceID: id, SourceType: types.ChunkSourceType, ChunkID: id,
				KnowledgeID: id, KnowledgeBaseID: "kb", Content: "current", TagID: "tag", IsEnabled: true,
			}, nil))
	}
	guarded, err := types.EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	ctx := types.WithExecutionTenant(context.Background(), 1)
	proof, err := types.CaptureAssetTaskResources(ctx, guarded, 1, "kb", []string{"a", "b"}, nil)
	require.NoError(t, err)
	encoded, err := json.Marshal(proof)
	require.NoError(t, err)
	var persisted types.AssetTaskContext
	require.NoError(t, json.Unmarshal(encoded, &persisted))
	admitted, ids, _, err := types.AdmitAssetTaskResources(ctx, guarded, 1, "kb", []string{"a", "b"}, nil, persisted)
	require.NoError(t, err)
	require.Len(t, ids, 2)
	return guarded, admitted, persisted
}

func TestAssetPostgresMutationsKeepRestoredRowsAndCurrentBatchWork(t *testing.T) {
	for _, operation := range []string{
		"chunks_update", "chunks_fields", "chunks_delete", "chunks_create", "indices_publish", "indices_enable",
		"indices_tag", "indices_delete_chunk", "indices_delete_source", "indices_delete_document",
	} {
		t.Run(operation, func(t *testing.T) {
			db, admitted, proof := assetMutationPostgres(t)
			require.NoError(t, db.Exec("INSERT INTO knowledge_asset_lifecycles VALUES(1,'a','trashed',1)").Error)
			require.NoError(t, db.Exec("UPDATE knowledge_asset_lifecycles SET state='active',version=2").Error)
			chunks := NewChunkRepository(db)
			indices := pgretrieve.NewPostgresRetrieveEngineRepository(db)
			switch operation {
			case "chunks_update":
				require.NoError(t, chunks.UpdateChunks(admitted, []*types.Chunk{
					{ID: "a", Content: "stale"}, {ID: "b", Content: "changed"},
				}))
			case "chunks_fields":
				require.NoError(t, chunks.UpdateChunkFieldsByIDs(admitted, 1, []string{"a", "b"},
					map[string]any{"content": "changed"}))
			case "chunks_delete":
				require.NoError(t, chunks.DeleteChunks(admitted, 1, []string{"a", "b"}))
			case "chunks_create":
				require.NoError(t, chunks.CreateChunks(admitted, []*types.Chunk{
					{ID: "new-a", TenantID: 1, KnowledgeID: "a", KnowledgeBaseID: "kb", Content: "stale"},
					{ID: "new-b", TenantID: 1, KnowledgeID: "b", KnowledgeBaseID: "kb", Content: "changed"},
				}))
			case "indices_publish":
				require.NoError(t, indices.BatchSave(admitted, []*types.IndexInfo{
					{
						SourceID: "a", SourceType: types.ChunkSourceType, ChunkID: "a", KnowledgeID: "a",
						KnowledgeBaseID: "kb", Content: "stale", IsEnabled: false,
					},
					{
						SourceID: "b", SourceType: types.ChunkSourceType, ChunkID: "b", KnowledgeID: "b",
						KnowledgeBaseID: "kb", Content: "changed", IsEnabled: false,
					},
				}, nil))
			case "indices_enable":
				require.NoError(t, indices.BatchUpdateChunkEnabledStatus(admitted,
					map[string]bool{"a": false, "b": false}))
			case "indices_tag":
				require.NoError(t, indices.BatchUpdateChunkTagID(admitted, map[string]string{"a": "new", "b": "new"}))
			case "indices_delete_chunk":
				require.NoError(t, indices.DeleteByChunkIDList(admitted, []string{"a", "b"}, 0, ""))
			case "indices_delete_source":
				require.NoError(t, indices.DeleteBySourceIDList(admitted, []string{"a", "b"}, 0, ""))
			case "indices_delete_document":
				require.NoError(t, indices.DeleteByKnowledgeIDList(admitted, []string{"a", "b"}, 0, ""))
			}
			var chunk struct {
				Content   string
				DeletedAt *string
			}
			require.NoError(t, db.Raw("SELECT content,deleted_at FROM chunks WHERE id='a'").Scan(&chunk).Error)
			require.Equal(t, "current", chunk.Content)
			require.Nil(t, chunk.DeletedAt)
			var rows []struct {
				SourceID, Content, TagID string
				IsEnabled                bool
			}
			require.NoError(t, db.Raw("SELECT source_id,content,tag_id,is_enabled FROM embeddings ORDER BY source_id").
				Scan(&rows).Error)
			require.NotEmpty(t, rows)
			require.Equal(t, "a", rows[0].SourceID)
			require.Equal(t, "current", rows[0].Content)
			require.True(t, rows[0].IsEnabled)
			require.Equal(t, "tag", rows[0].TagID)
			switch operation {
			case "chunks_update", "chunks_fields":
				var content string
				require.NoError(t, db.Raw("SELECT content FROM chunks WHERE id='b'").Scan(&content).Error)
				require.Equal(t, "changed", content)
			case "chunks_delete":
				var count int64
				require.NoError(t, db.Raw("SELECT count(*) FROM chunks WHERE id='b' AND deleted_at IS NULL").
					Scan(&count).Error)
				require.Zero(t, count)
			case "chunks_create":
				var created []string
				require.NoError(t, db.Raw("SELECT id FROM chunks WHERE id IN ('new-a','new-b')").Scan(&created).Error)
				require.Equal(t, []string{"new-b"}, created)
			case "indices_publish":
				require.Len(t, rows, 2)
				require.Equal(t, "changed", rows[1].Content)
			case "indices_enable":
				require.Len(t, rows, 2)
				require.False(t, rows[1].IsEnabled)
			case "indices_tag":
				require.Len(t, rows, 2)
				require.Equal(t, "new", rows[1].TagID)
			default:
				require.Len(t, rows, 1)
			}
			_, valid, _, err := types.AdmitAssetTaskResources(admitted, db, 1, "kb", []string{"a", "b"}, nil, proof)
			require.NoError(t, err)
			require.Equal(t, []string{"b"}, valid, "restart reuses the original proof")
		})
	}
}

func TestAssetPostgresSameIdentityCurrentGenerationStillPublishes(t *testing.T) {
	db, ctx, _ := assetMutationPostgres(t)
	require.NoError(t, db.Exec("INSERT INTO knowledge_asset_lifecycles VALUES(1,'a','active',2)").Error)
	_, err := types.CaptureAssetTaskResources(ctx, db, 1, "kb", []string{"a"}, nil)
	require.ErrorIs(t, err, types.ErrAssetTaskSuperseded, "an existing task cannot renew its proof")
	ctx = types.WithExecutionTenant(context.Background(), 1)
	proof, err := types.CaptureAssetTaskResources(ctx, db, 1, "kb", []string{"a"}, nil)
	require.NoError(t, err)
	admitted, ids, _, err := types.AdmitAssetTaskResources(ctx, db, 1, "kb", []string{"a"}, nil, proof)
	require.NoError(t, err)
	require.Equal(t, []string{"a"}, ids)
	require.NoError(t, NewChunkRepository(db).UpdateChunkFieldsByIDs(admitted, 1, ids,
		map[string]any{"content": "fresh"}))
	require.NoError(t, pgretrieve.NewPostgresRetrieveEngineRepository(db).Save(admitted,
		&types.IndexInfo{
			SourceID: "a", SourceType: types.ChunkSourceType, ChunkID: "a", KnowledgeID: "a",
			KnowledgeBaseID: "kb", Content: "fresh", IsEnabled: true,
		}, nil))
	var content string
	require.NoError(t, db.Raw("SELECT content FROM embeddings WHERE source_id='a'").Scan(&content).Error)
	require.Equal(t, "fresh", content)
	foreign, ids, _, err := types.AdmitAssetTaskResources(types.WithExecutionTenant(context.Background(), 2),
		db, 2, "kb", []string{"a"}, nil, proof)
	require.NoError(t, err)
	require.Empty(t, ids)
	require.NoError(t, NewChunkRepository(db).UpdateChunkFieldsByIDs(foreign, 1, []string{"a"},
		map[string]any{"content": "foreign"}))
	require.NoError(t, db.Raw("SELECT content FROM chunks WHERE id='a'").Scan(&content).Error)
	require.Equal(t, "fresh", content)
}

func TestAssetIndexDeleteOutboxRetainsOriginalProofAfterChunkRemoval(t *testing.T) {
	db, ctx, _ := assetMutationPostgres(t)
	chunks := &chunkRepository{db: db}
	proof, ids, err := chunks.SnapshotAssetTagDelete(ctx, 1, "kb", "tag", nil)
	require.NoError(t, err)
	admitted, _, _, err := types.AdmitAssetTaskResources(ctx, db, 1, "kb", nil, ids, proof)
	require.NoError(t, err)
	proof.DispatchKey = "asset-index-delete:test"
	deleted, err := chunks.DeleteChunksByTagIDWithAssetTask(admitted, 1, "kb", "tag", nil,
		types.IndexDeletePayload{AssetTaskContext: proof, TenantID: 1, KnowledgeBaseID: "kb"})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"a", "b"}, deleted)
	var intent types.TaskPendingOp
	require.NoError(t, db.Where("dedup_key=?", proof.DispatchKey).Take(&intent).Error)
	var persisted types.IndexDeletePayload
	require.NoError(t, json.Unmarshal(intent.Payload, &persisted))
	require.Equal(t, proof.Resources, persisted.Resources)
	require.NoError(t, db.Exec("INSERT INTO knowledge_asset_lifecycles VALUES(1,'a','active',2)").Error)
	work, _, allowed, err := types.AdmitAssetTaskResources(types.WithExecutionTenant(context.Background(), 1),
		db, 1, "kb", nil, persisted.ChunkIDs, persisted.AssetTaskContext)
	require.NoError(t, err)
	require.Equal(t, []string{"b"}, allowed)
	require.NoError(t, pgretrieve.NewPostgresRetrieveEngineRepository(db).DeleteByChunkIDList(work, allowed, 0, ""))
	var remaining []string
	require.NoError(t, db.Raw("SELECT chunk_id FROM embeddings").Scan(&remaining).Error)
	require.Equal(t, []string{"a"}, remaining)
	_, _, _, err = types.AdmitAssetTaskResources(ctx, db, 1, "kb", nil, ids, types.AssetTaskContext{})
	require.ErrorIs(t, err, types.ErrAssetTaskSuperseded, "legacy chunk-only delivery cannot adopt restored owners")
}
