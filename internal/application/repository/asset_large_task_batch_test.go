package repository

import (
	"context"
	"errors"
	"fmt"
	"testing"

	pgretrieve "github.com/Tencent/WeKnora/internal/application/repository/retriever/postgres"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const assetLargeMutationRows = 14000

func assetLargeMutationFixture(t *testing.T) (*gorm.DB, context.Context, []string) {
	t.Helper()
	db, _, _ := assetMutationPostgres(t)
	require.NoError(t, db.Exec(`INSERT INTO chunks
(id,tenant_id,knowledge_id,knowledge_base_id,content,tag_id,chunk_type,status,flags,is_enabled)
SELECT 'large-'||lpad(i::text,5,'0'),1,'a','kb','bulk','bulk-tag','faq',1,3,true
FROM generate_series(1,?) AS series(i)`, assetLargeMutationRows).Error)
	require.NoError(t, db.Exec(`INSERT INTO chunks
(id,tenant_id,knowledge_id,knowledge_base_id,content,tag_id,chunk_type,status,flags,is_enabled) VALUES
('unselected',1,'a','kb','protected','bulk-tag','faq',1,3,true),
('foreign-tenant',2,'a','kb','protected','bulk-tag','faq',1,3,true),
('foreign-kb',1,'a','foreign','protected','bulk-tag','faq',1,3,true)`).Error)
	require.NoError(t, db.Exec(`INSERT INTO embeddings
(source_id,source_type,chunk_id,knowledge_id,knowledge_base_id,content,dimension,tag_id,is_enabled)
SELECT id,0,id,knowledge_id,knowledge_base_id,'bulk',0,'bulk-tag',true
FROM chunks WHERE id LIKE 'large-%'`).Error)
	require.NoError(t, db.Exec(`INSERT INTO embeddings
(source_id,source_type,chunk_id,knowledge_id,knowledge_base_id,content,dimension,tag_id,is_enabled) VALUES
('unselected',0,'unselected','a','kb','protected',0,'bulk-tag',true),
('foreign-kb',0,'large-00001','a','foreign','protected',0,'bulk-tag',true),
('large-00001',1,'large-00001','foreign','foreign','protected',0,'bulk-tag',true)`).Error)
	require.NoError(t, db.Exec(`INSERT INTO embeddings
(source_id,source_type,chunk_id,knowledge_id,knowledge_base_id,content,dimension,embedding,tag_id,is_enabled)
VALUES('large-00001',2,'large-00001','a','kb','bulk',3,'[1,0,0]'::public.halfvec,'bulk-tag',true)`).Error)
	ids := make([]string, 0, assetLargeMutationRows)
	for i := 1; i <= assetLargeMutationRows; i++ {
		ids = append(ids, fmt.Sprintf("large-%05d", i))
	}
	ctx := types.WithExecutionTenant(context.Background(), 1)
	proof, err := types.CaptureAssetTaskResources(ctx, db, 1, "kb", nil, ids)
	require.NoError(t, err)
	item := proof.Resources["a"]
	item.TargetKBID, item.TaskID, item.Mode = "destination", "large-move", "reuse_vectors"
	proof.Resources["a"] = item
	ctx, admitted, _, err := types.AdmitAssetTaskResources(ctx, db, 1, "kb", []string{"a"}, nil, proof)
	require.NoError(t, err)
	require.Equal(t, []string{"a"}, admitted)
	return db, ctx, ids
}

func TestAssetLargeDocumentMutationsBoundOwnerPredicatesAndKeepSiblings(t *testing.T) {
	for _, operation := range []string{
		"chunks_delete", "chunks_move", "unindexed", "tag_fields", "flags",
		"indices_delete", "indices_move", "indices_enabled", "indices_tag",
	} {
		t.Run(operation, func(t *testing.T) {
			db, ctx, ids := assetLargeMutationFixture(t)
			chunks := NewChunkRepository(db)
			indices := pgretrieve.NewPostgresRetrieveEngineRepository(db)
			var returned []string
			var err error
			switch operation {
			case "chunks_delete":
				err = chunks.DeleteChunksByKnowledgeID(ctx, 1, "a")
			case "chunks_move":
				err = chunks.MoveChunksByKnowledgeID(ctx, 1, "a", "destination")
			case "unindexed":
				var deleted []*types.Chunk
				deleted, err = chunks.DeleteUnindexedChunks(ctx, 1, "a")
				for _, chunk := range deleted {
					require.Equal(t, "bulk", chunk.Content, "return admitted chunk bodies")
					returned = append(returned, chunk.ID)
				}
			case "tag_fields":
				next := "changed"
				returned, err = chunks.UpdateChunkFieldsByTagID(ctx, 1, "kb", "bulk-tag", nil, 0, 0, &next, nil)
			case "flags":
				set, clearFlags := map[string]types.ChunkFlags{}, map[string]types.ChunkFlags{}
				for _, id := range append(append([]string(nil), ids...), "unselected", "foreign-tenant", "foreign-kb") {
					set[id], clearFlags[id] = 4, 1
				}
				err = chunks.UpdateChunkFlagsBatch(ctx, 1, "kb", set, clearFlags)
			case "indices_delete":
				err = indices.DeleteByKnowledgeIDList(ctx, []string{"a"}, 3, "")
			case "indices_move":
				err = indices.(interfaces.KnowledgeIndexMover).
					MoveKnowledgeIndices(ctx, "kb", "destination", "a", nil, 3, "")
			case "indices_enabled":
				status := map[string]bool{"unselected": false}
				for _, id := range ids {
					status[id] = false
				}
				err = indices.BatchUpdateChunkEnabledStatus(ctx, status)
			case "indices_tag":
				tags := map[string]string{"unselected": "changed"}
				for _, id := range ids {
					tags[id] = "changed"
				}
				err = indices.BatchUpdateChunkTagID(ctx, tags)
			}
			require.NoError(t, err)
			if operation == "unindexed" || operation == "tag_fields" {
				require.ElementsMatch(t, ids, returned, "return values must aggregate every admitted batch")
			}
			var affected int64
			condition, table := "deleted_at IS NOT NULL", "chunks"
			switch operation {
			case "chunks_move":
				condition = "knowledge_base_id='destination'"
			case "tag_fields":
				condition = "tag_id='changed'"
			case "flags":
				condition = "flags=6"
			case "indices_delete", "indices_move", "indices_enabled", "indices_tag":
				table = "embeddings"
				condition = "content='bulk'"
				if operation == "indices_move" {
					condition += " AND knowledge_base_id='destination'"
				} else if operation == "indices_enabled" {
					condition += " AND is_enabled=false"
				} else if operation == "indices_tag" {
					condition += " AND tag_id='changed'"
				}
			}
			require.NoError(t, db.Raw("SELECT count(*) FROM "+table+" WHERE "+condition).
				Scan(&affected).Error)
			if operation == "indices_delete" {
				require.Zero(t, affected)
			} else if table == "embeddings" {
				require.EqualValues(t, assetLargeMutationRows+1, affected,
					"retain multi-source and dimension semantics")
			} else {
				require.EqualValues(t, assetLargeMutationRows, affected)
			}
			var protected int64
			require.NoError(t, db.Raw(`SELECT count(*) FROM chunks WHERE content='protected'
AND deleted_at IS NULL AND tag_id='bulk-tag' AND flags=3`).Scan(&protected).Error)
			require.EqualValues(t, 3, protected)
			require.NoError(t, db.Raw(`SELECT count(*) FROM embeddings WHERE content='protected'
AND tag_id='bulk-tag' AND is_enabled=true`).Scan(&protected).Error)
			require.EqualValues(t, 3, protected)
		})
	}
}

func TestAssetLargeMutationLateBatchFailureRollsBackAllEarlierWrites(t *testing.T) {
	for _, operation := range []string{"chunks_delete", "unindexed", "indices_move", "chunks_delete_cancel"} {
		t.Run(operation, func(t *testing.T) {
			db, ctx, _ := assetLargeMutationFixture(t)
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			failure := errors.New("synthetic late mutation batch failure")
			if operation == "chunks_delete_cancel" {
				failure = context.Canceled
			}
			calls, firstAffected := 0, int64(0)
			before := func(tx *gorm.DB) {
				calls++
				if calls == 2 {
					_ = tx.AddError(failure)
				}
			}
			after := func(tx *gorm.DB) {
				if calls == 1 {
					firstAffected = tx.RowsAffected
					if operation == "chunks_delete_cancel" {
						cancel()
					}
				}
			}
			var err error
			if operation != "indices_move" {
				require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register("asset_late_before", before))
				require.NoError(t, db.Callback().Delete().After("gorm:delete").Register("asset_late_after", after))
				if operation == "unindexed" {
					var deleted []*types.Chunk
					deleted, err = NewChunkRepository(db).DeleteUnindexedChunks(ctx, 1, "a")
					require.Nil(t, deleted, "rolled-back bodies must not be returned")
				} else {
					err = NewChunkRepository(db).DeleteChunksByKnowledgeID(ctx, 1, "a")
				}
			} else {
				require.NoError(t, db.Callback().Update().Before("gorm:update").Register("asset_late_before", before))
				require.NoError(t, db.Callback().Update().After("gorm:update").Register("asset_late_after", after))
				err = pgretrieve.NewPostgresRetrieveEngineRepository(db).(interfaces.KnowledgeIndexMover).
					MoveKnowledgeIndices(ctx, "kb", "destination", "a", nil, 3, "")
			}
			require.ErrorIs(t, err, failure)
			if operation == "chunks_delete_cancel" {
				require.Equal(t, 1, calls)
			} else {
				require.Equal(t, 2, calls)
			}
			require.Positive(t, firstAffected, "the first mutation must actually execute before the later failure")
			var count int64
			require.NoError(t, db.Raw("SELECT count(*) FROM chunks WHERE id LIKE 'large-%' AND deleted_at IS NULL").
				Scan(&count).Error)
			require.EqualValues(t, assetLargeMutationRows, count)
			require.NoError(t, db.Raw(`SELECT count(*) FROM embeddings
WHERE content='bulk' AND knowledge_base_id='kb'`).
				Scan(&count).Error)
			require.EqualValues(t, assetLargeMutationRows+1, count, "later error rolls back every earlier batch")
		})
	}
}

func TestAssetTaskMutationBatchingPreservesKnowledgeAndEmptyCallbackContracts(t *testing.T) {
	db, _, _ := assetMutationPostgres(t)
	require.NoError(t, db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,metadata)
SELECT 'document-'||i::text,1,'kb','{}' FROM generate_series(1,1001) AS series(i)`).Error)
	var ids []string
	for i := 1; i <= 1001; i++ {
		ids = append(ids, fmt.Sprintf("document-%d", i))
	}
	ctx := types.WithExecutionTenant(context.Background(), 1)
	calls := 0
	require.NoError(t, types.WithAssetTaskRows(ctx, db, "knowledges", "id", ids,
		func(_ *gorm.DB, allowed []string) error {
			calls++
			require.ElementsMatch(t, ids, allowed, "create/upsert must receive the complete admitted document set")
			return nil
		}))
	require.Equal(t, 1, calls)
	calls = 0
	require.NoError(t, types.WithAssetTaskRows(ctx, db, "chunks", "knowledge_id", []string{"missing"},
		func(_ *gorm.DB, allowed []string) error {
			calls++
			require.Empty(t, allowed)
			return nil
		}))
	require.Equal(t, 1, calls, "an empty selection retains its existing single no-op callback")
	calls = 0
	require.NoError(t, types.WithAssetTaskRows(ctx, db, "chunks", "id", nil,
		func(*gorm.DB, []string) error { calls++; return nil }))
	require.Zero(t, calls, "empty selectors still perform no callback")
}

func TestAssetUnindexedCleanupPreservesHydrationGuardFailure(t *testing.T) {
	db, ctx, _ := assetMutationPostgres(t)
	reads := 0
	require.NoError(t, db.Callback().Query().After("gorm:after_query").
		Register("asset_unindexed_read_guard", func(tx *gorm.DB) {
			chunks, bodyRead := tx.Statement.Dest.(*[]*types.Chunk)
			if !bodyRead {
				return
			}
			reads++
			require.Len(t, *chunks, 1)
			require.Equal(t, "a", (*chunks)[0].ID)
			_ = tx.AddError(types.ErrLegacySourceRestricted)
		}))
	deleted, err := NewChunkRepository(db).DeleteUnindexedChunks(ctx, 1, "a")
	require.ErrorIs(t, err, types.ErrLegacySourceRestricted)
	require.Nil(t, deleted)
	require.Equal(t, 1, reads, "admitted bodies must still pass normal query guards")
	var count int64
	require.NoError(t, db.Raw("SELECT count(*) FROM chunks WHERE id='a' AND deleted_at IS NULL").Scan(&count).Error)
	require.EqualValues(t, 1, count)
}
