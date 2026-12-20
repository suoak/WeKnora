package types_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/testutil/syncdb"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func assetGenerationDB(t *testing.T, backend string) *gorm.DB {
	t.Helper()
	db := syncdb.Open(t, backend)
	for _, sql := range []string{
		`CREATE TABLE knowledge_bases(id TEXT PRIMARY KEY,tenant_id BIGINT,deleted_at TIMESTAMP)`,
		`CREATE TABLE knowledges(id TEXT PRIMARY KEY,tenant_id BIGINT,knowledge_base_id TEXT,
metadata TEXT,deleted_at TIMESTAMP)`,
		`CREATE TABLE chunks(id TEXT PRIMARY KEY,tenant_id BIGINT,knowledge_id TEXT,knowledge_base_id TEXT,
content TEXT,deleted_at TIMESTAMP)`,
		`CREATE TABLE knowledge_asset_lifecycles(tenant_id BIGINT,knowledge_id TEXT,state TEXT,version BIGINT,
PRIMARY KEY(tenant_id,knowledge_id))`,
		`INSERT INTO knowledge_bases(id,tenant_id) VALUES('kb',1),('dest',1),('foreign',2)`,
		`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,metadata)
VALUES('a',1,'kb','{}'),('b',1,'kb','{}'),('foreign',2,'foreign','{}')`,
		`INSERT INTO chunks(id,tenant_id,knowledge_id,knowledge_base_id,content)
VALUES('same',1,'a','kb','current'),('b-chunk',1,'b','kb','current'),('foreign',2,'foreign','foreign','foreign')`,
	} {
		require.NoError(t, db.Exec(sql).Error)
	}
	guarded, err := types.EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	return guarded
}

type assetUntrustedMetadataKey struct{}

func TestAssetPersistedBatchGenerationAndExactOwners(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := assetGenerationDB(t, backend)
			actor := types.Caller{TenantID: 1, UserID: "actor", Role: types.TenantRoleAdmin}
			ctx := types.WithExecutionTenant(types.WithCaller(context.Background(), actor), 1)
			proof, err := types.CaptureAssetTaskResources(ctx, db, 1, "kb", nil, []string{"same", "b-chunk"})
			require.NoError(t, err)
			encoded, err := json.Marshal(proof)
			require.NoError(t, err)
			var persisted types.AssetTaskContext
			require.NoError(t, json.Unmarshal(encoded, &persisted))
			old, ids, chunks, err := types.AdmitAssetTaskResources(ctx, db, 1, "kb", nil,
				[]string{"same", "b-chunk"}, persisted)
			require.NoError(t, err)
			require.Len(t, ids, 2)
			require.Len(t, chunks, 2)
			require.Equal(t, actor, types.CallerFromContext(old))
			child := struct {
				types.AssetTaskContext
				KnowledgeID string
			}{KnowledgeID: "b"}
			types.StampAssetTask(types.AssetTaskResourceContext(old, "b"), &child)
			require.Len(t, child.Resources, 1)
			require.Contains(t, child.Resources, "b")
			profile := struct {
				types.AssetTaskContext
				KnowledgeBaseID string
			}{KnowledgeBaseID: "kb"}
			types.StampAssetTask(old, &profile)
			require.Nil(t, profile.Resources, "a document batch must not disable unrelated whole-KB work")
			require.NoError(t, db.Exec(`INSERT INTO knowledge_asset_lifecycles VALUES(1,'a','trashed',1)`).Error)
			require.NoError(t, db.Exec(`UPDATE knowledge_asset_lifecycles SET state='active',version=2
WHERE knowledge_id='a'`).Error)
			// Even an already admitted in-memory task must recheck before writing.
			require.NoError(t, types.WithAssetTaskRows(old, db, "chunks", "id", []string{"same", "b-chunk"},
				func(tx *gorm.DB, allowed []string) error {
					return tx.Table("chunks").Where("id IN ?", allowed).Update("content", "published").Error
				}))
			var a, b string
			require.NoError(t, db.Raw("SELECT content FROM chunks WHERE id='same'").Scan(&a).Error)
			require.NoError(t, db.Raw("SELECT content FROM chunks WHERE id='b-chunk'").Scan(&b).Error)
			require.Equal(t, "current", a)
			require.Equal(t, "published", b)
			_, ids, chunks, err = types.AdmitAssetTaskResources(ctx, db, 1, "kb", nil,
				[]string{"same", "b-chunk"}, persisted)
			require.NoError(t, err)
			require.Equal(t, []string{"b"}, ids)
			require.Equal(t, []string{"b-chunk"}, chunks)
			_, ids, _, err = types.AdmitAssetTaskResources(ctx, db, 2, "kb", nil, []string{"same"}, persisted)
			require.NoError(t, err)
			require.Empty(t, ids, "cross-tenant proof must not be inherited")
			_, _, _, err = types.AdmitAssetTaskResources(ctx, db, 1, "kb", nil,
				[]string{"same"}, types.AssetTaskContext{})
			require.ErrorIs(t, err, types.ErrAssetTaskSuperseded, "legacy chunk-only tasks prove no document owner")
			current, err := types.CaptureAssetTaskResources(ctx, db, 1, "kb", nil, []string{"same"})
			require.NoError(t, err)
			require.EqualValues(t, 2, current.Resources["a"].Version)
			fresh, _, _, err := types.AdmitAssetTaskResources(ctx, db, 1, "kb", nil, []string{"same"}, current)
			require.NoError(t, err)
			require.NoError(t, types.WithAssetTaskRows(fresh, db, "chunks", "id", []string{"same"},
				func(tx *gorm.DB, allowed []string) error {
					return tx.Table("chunks").Where("id IN ?", allowed).
						Update("content", "current-generation").Error
				}))
			require.NoError(t, db.Raw("SELECT content FROM chunks WHERE id='same'").Scan(&a).Error)
			require.Equal(t, "current-generation", a)
			require.EqualValues(t, 0, persisted.Resources["a"].Version, "retry proof is never restamped")
			_, ok := types.AssetTaskResources(context.WithValue(ctx, assetUntrustedMetadataKey{}, current.Resources))
			require.False(t, ok, "HTTP/metadata values do not install the private fence")
		})
	}
}

func TestAssetMoveProofRequiresOriginalOperationAndGeneration(t *testing.T) {
	db := assetGenerationDB(t, "sqlite")
	ctx := types.WithExecutionTenant(context.Background(), 1)
	proof, err := types.CaptureAssetTaskResources(ctx, db, 1, "kb", []string{"a"}, nil)
	require.NoError(t, err)
	item := proof.Resources["a"]
	item.TaskID = "move-1"
	item.TargetKBID = "dest"
	item.Mode = "reuse_vectors"
	proof.Resources["a"] = item
	state := map[string]any{types.KnowledgeTransferMetadataKey: map[string]any{
		"task_id": "move-1", "operation": "move", "source_kb": "kb", "target_kb": "dest",
		"source_id": "a", "mode": "reuse_vectors", "phase": "done", "wiki_chunk_ids": []string{"same"},
	}}
	metadata, err := json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, db.Exec("UPDATE knowledges SET knowledge_base_id='dest',metadata=? WHERE id='a'",
		string(metadata)).Error)
	_, ids, _, err := types.AdmitAssetTaskResources(ctx, db, 1, "kb", []string{"a"}, nil, proof)
	require.NoError(t, err)
	require.Equal(t, []string{"a"}, ids, "restart can complete its own durable move phase")
	wrong, _ := types.BindAssetMoveTask(proof, 1, "kb", "dest", "other-operation", "reuse_vectors", []string{"a"})
	require.Empty(t, wrong.Resources)
	item.TaskID = "other-operation"
	proof.Resources["a"] = item
	_, ids, _, err = types.AdmitAssetTaskResources(ctx, db, 1, "kb", []string{"a"}, nil, proof)
	require.NoError(t, err)
	require.Empty(t, ids)
	item.TaskID = "move-1"
	proof.Resources["a"] = item
	require.NoError(t, db.Exec("INSERT INTO knowledge_asset_lifecycles VALUES(1,'a','active',2)").Error)
	_, ids, _, err = types.AdmitAssetTaskResources(ctx, db, 1, "kb", []string{"a"}, nil, proof)
	require.NoError(t, err)
	require.Empty(t, ids, "restoring the moved document cannot renew old admission")
}

func TestAssetBatchAdmissionPropagatesDependencyAndCancellation(t *testing.T) {
	db := assetGenerationDB(t, "sqlite")
	ctx := types.WithExecutionTenant(context.Background(), 1)
	proof, err := types.CaptureAssetTaskResources(ctx, db, 1, "kb", []string{"a"}, nil)
	require.NoError(t, err)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, _, _, err = types.AdmitAssetTaskResources(canceled, db, 1, "kb", []string{"a"}, nil, proof)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, db.Exec("DROP TABLE knowledge_asset_lifecycles").Error)
	_, _, _, err = types.AdmitAssetTaskResources(ctx, db, 1, "kb", []string{"a"}, nil, proof)
	require.Error(t, err)
	require.NotErrorIs(t, err, types.ErrAssetTaskSuperseded)
	require.NotErrorIs(t, err, types.ErrAssetNotVisible)
}

func TestAssetFirstTrashCannotRaceVersionZeroMutationPostgres(t *testing.T) {
	db := assetGenerationDB(t, "postgres")
	ctx, cancel := context.WithTimeout(types.WithExecutionTenant(context.Background(), 1), 10*time.Second)
	defer cancel()
	proof, err := types.CaptureAssetTaskResources(ctx, db, 1, "kb", nil, []string{"same"})
	require.NoError(t, err)
	admitted, _, _, err := types.AdmitAssetTaskResources(ctx, db, 1, "kb", nil, []string{"same"}, proof)
	require.NoError(t, err)
	locked, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	releaseWriter := func() { once.Do(func() { close(release) }) }
	defer releaseWriter()
	finished := make(chan error, 1)
	go func() {
		finished <- types.WithAssetTaskRows(admitted, db, "chunks", "id", []string{"same"},
			func(tx *gorm.DB, ids []string) error {
				close(locked)
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
				return tx.Table("chunks").Where("id IN ?", ids).Update("content", "before-trash").Error
			})
	}()
	select {
	case <-locked:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// The lifecycle protocol locks this same KB before introducing its first
	// journal row. NOWAIT proves exclusion without a timing-based assertion.
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row struct{ ID string }
		return tx.Raw("SELECT id FROM knowledge_bases WHERE id='kb' FOR UPDATE NOWAIT").Scan(&row).Error
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "55P03", "first trash must wait on the writer's parent lock")
	releaseWriter()
	require.NoError(t, <-finished)
	require.NoError(t, db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row struct{ ID string }
		if err := tx.Raw("SELECT id FROM knowledge_bases WHERE id='kb' FOR UPDATE").Scan(&row).Error; err != nil {
			return err
		}
		if err := tx.Raw("SELECT id FROM knowledges WHERE id='a' FOR UPDATE").Scan(&row).Error; err != nil {
			return err
		}
		return tx.Exec("INSERT INTO knowledge_asset_lifecycles VALUES(1,'a','trashed',1)").Error
	}))
	require.NoError(t, db.Exec("UPDATE knowledge_asset_lifecycles SET state='active',version=2").Error)
	writes := 0
	require.NoError(t, types.WithAssetTaskRows(admitted, db, "chunks", "id", []string{"same"},
		func(*gorm.DB, []string) error { writes++; return nil }))
	require.Zero(t, writes, "the persisted version-zero task cannot publish after restore")
}
