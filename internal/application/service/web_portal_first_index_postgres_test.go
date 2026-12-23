package service

import (
	"context"
	"encoding/json"
	"testing"

	pgretriever "github.com/Tencent/WeKnora/internal/application/repository/retriever/postgres"
	"github.com/Tencent/WeKnora/internal/application/service/retriever"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"

	"github.com/Tencent/WeKnora/internal/application/access"
)

// The existing source fixture provides actual persisted local bytes, manifest
// and a unique resource binding. These tests add real PG vector/BM25 rows, never
// disable source guards, and use a strict context with no HTTP local-source flag.
func TestWebPortalFirstIndexStrictPostgresBodyRetrieval(t *testing.T) {
	f, attempt := exactSourceFixture(t, false)
	prepareWebPersonalSearchCatalog(t, f)
	id := attempt.LogicalKnowledgeID
	pool, err := f.db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	require.NoError(t, f.db.Exec("SELECT set_config('search_path',current_schema()||',public',false)").Error)
	for _, ddl := range []string{
		`CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public`,
		`CREATE EXTENSION IF NOT EXISTS pg_search WITH SCHEMA public`,
		`ALTER TABLE knowledge_bases ADD COLUMN IF NOT EXISTS type text DEFAULT 'document'`,
		`ALTER TABLE knowledge_bases ADD COLUMN IF NOT EXISTS is_temporary bool DEFAULT false`,
		`ALTER TABLE embeddings ADD COLUMN id bigserial PRIMARY KEY,
ADD COLUMN created_at timestamptz DEFAULT now(), ADD COLUMN updated_at timestamptz DEFAULT now(),
ADD COLUMN source_id text NOT NULL, ADD COLUMN source_type int NOT NULL, ADD COLUMN chunk_id text,
ADD COLUMN knowledge_base_id text, ADD COLUMN tag_id text, ADD COLUMN content text,
ADD COLUMN dimension int NOT NULL, ADD COLUMN embedding public.halfvec, ADD COLUMN is_enabled bool,
ADD CONSTRAINT first_index_source_unique UNIQUE(source_id,source_type)`,
		`CREATE INDEX first_index_web_bm25 ON embeddings USING bm25(id,knowledge_base_id,content,knowledge_id,chunk_id)
WITH(key_field='id')`,
		`INSERT INTO tenants(id,name,status,created_at,updated_at)
VALUES(2,'Viewer workspace','active',now(),now())`,
		`UPDATE users SET tenant_id=2 WHERE id='B'`,
		`DELETE FROM tenant_members WHERE user_id='B'`,
		`INSERT INTO tenant_members(user_id,tenant_id,role,status) VALUES('B',2,'viewer','active')`,
	} {
		require.NoError(t, f.db.Exec(ddl).Error)
	}
	require.NoError(
		t,
		f.db.Exec("UPDATE knowledges SET parse_status='completed',enable_status='enabled' WHERE id=?", id).Error,
	)
	chunk := &types.Chunk{
		ID: "first-index-text", TenantID: 1, KnowledgeID: id, KnowledgeBaseID: "kb",
		Content: "needle first index canonical original", ChunkType: types.ChunkTypeText, IsEnabled: true,
	}
	require.NoError(t, f.db.Create(chunk).Error)
	// Receipt construction needs only fixture metadata. A canonical body read
	// must remain denied until the verified publication has been installed.
	var indexInput struct{ Title, FileHash string }
	require.NoError(t, f.db.Table("knowledges").Select("title,file_hash").Where("id=?", id).
		Take(&indexInput).Error)
	row := types.Knowledge{Title: indexInput.Title}
	require.NoError(t, f.db.Exec(`INSERT INTO embeddings(source_id,source_type,chunk_id,knowledge_id,
knowledge_base_id,content,dimension,embedding,is_enabled) VALUES(?,?,?,?,?,?,3,'[1,0,0]',true)`,
		chunk.ID, types.ChunkSourceType, chunk.ID, id, "kb", buildKnowledgeIndexContent(&row, chunk.Content)).Error)
	payload, err := json.Marshal(map[string]any{
		"payload_version": 1, "knowledge_id": id, "attempt_id": attempt.ID,
		"manifest_sha256": attempt.ManifestHash, "file_hash": indexInput.FileHash, "text_chunks": 1,
		"pg_vector_rows_verified": true, "bm25_document_readback": true,
	})
	require.NoError(t, err)
	require.NoError(t, f.db.Create(&types.TaskPendingOp{
		TenantID: 1, TaskType: "knowledge:index_receipt",
		Scope: personalIndexReceiptScope, ScopeID: id,
		DedupKey: "index-" + attempt.ID, Op: "verified", Payload: payload,
	}).Error)
	viewer := types.WithPrincipal(context.Background(), types.Principal{Type: types.PrincipalWebUser, ID: "B"})
	viewer = types.WithCaller(viewer, types.Caller{UserID: "B", TenantID: 2, Role: types.TenantRoleViewer})
	viewer = types.WithExecutionTenant(viewer, 2)
	require.Nil(t, viewer.Value(types.KBGrantsContextKey), "no inherited membership or KB capability")
	var sourceMemberships int64
	require.NoError(
		t,
		f.db.Table("tenant_members").Where("user_id='B' AND tenant_id=1").Count(&sourceMemberships).Error,
	)
	require.Zero(t, sourceMemberships, "public-only reader has no target membership")
	require.False(t, types.LocalSourceContentRead(viewer))
	driver := retriever.NewKVHybridRetrieveEngine(pgretriever.NewPostgresRetrieveEngineRepository(f.db),
		types.PostgresRetrieverEngineType)
	ordinary, err := driver.Retrieve(viewer, types.RetrieveParams{
		Query: "needle",
		KnowledgeBaseIDs: []string{
			"kb",
		}, KnowledgeIDs: []string{id}, TopK: 4, RetrieverType: types.KeywordsRetrieverType,
	})
	require.NoError(t, err)
	for _, group := range ordinary {
		require.NoError(t, group.Error)
		require.Empty(t, group.Results)
	}
	parsed, _ := webPortalExactTestBinding(viewer, t, 1, "kb", id)
	read, handled, err := f.p.indexedLocalReadContext(parsed, id)
	require.True(t, handled)
	require.NoError(t, err)
	_, _, _, _, exact := types.ExactPublishedDocumentIdentity(read)
	require.False(t, exact)
	for _, mode := range []types.RetrieverType{types.KeywordsRetrieverType, types.VectorRetrieverType} {
		groups, err := driver.Retrieve(read, types.RetrieveParams{
			Query: "needle", Embedding: []float32{1, 0, 0},
			KnowledgeBaseIDs: []string{"kb"}, KnowledgeIDs: []string{id}, TopK: 4, RetrieverType: mode,
		})
		require.NoError(t, err)
		count := 0
		for _, group := range groups {
			require.NoError(t, group.Error)
			for _, hit := range group.Results {
				count++
				require.Equal(t, chunk.Content, hit.Content)
			}
		}
		require.Equal(t, 1, count, "strict native first-index path must retrieve the original body")
	}
	model := &types.Model{
		ID: "web-fixture-embedding", TenantID: 1,
		Type: types.ModelTypeEmbedding, Status: types.ModelStatusActive,
	}
	model.Parameters.EmbeddingParameters.Dimension = 3
	combined := actualWebPersonalSearchService(t, f, webPersonalQueryModels{
		model: model, query: webPersonalQueryVector{vector: []float32{1, 0, 0}},
	})
	combinedResult, err := combined.Search(viewer, WebDocumentSearchRequest{
		Query: "needle", Scope: "current_kb", KBID: "kb", Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, combinedResult.Documents, 1)
	require.Equal(t, id, combinedResult.Documents[0].DocumentID)
	require.Contains(t, combinedResult.Documents[0].Snippet, "needle")
	preview, err := combined.PreviewAt(viewer, id, chunk.ID)
	require.NoError(t, err)
	require.NotEmpty(t, preview.Chunks)
	file, _, err := f.ks.GetKnowledgeFile(read, id)
	require.ErrorIs(t, err, types.ErrExactDocumentScope)
	require.Nil(t, file)
	for _, mutate := range []string{
		"UPDATE task_pending_ops SET op='staging' WHERE scope='personal_index_receipt'",
		"UPDATE chunks SET content='changed' WHERE id='first-index-text'",
		"UPDATE embeddings SET embedding='[0,1,0]'",
		"UPDATE resources SET content_hash='tampered'",
		"UPDATE tenant_members SET status='inactive' WHERE user_id='B'",
	} {
		t.Run(mutate, func(t *testing.T) {
			tx := f.db.Begin()
			defer tx.Rollback()
			require.NoError(t, tx.Exec(mutate).Error)
			// Revalidate the already-issued publication fingerprint, not a newly
			// captured snapshot after mutation. The verifier reads this owned tx.
			originalDB := f.s.db
			f.s.db = tx
			defer func() { f.s.db = originalDB }()
			_, err := types.CheckExactPublishedDocumentRead(read)
			require.Error(t, err)
		})
	}
	_, _, err = f.p.indexedLocalReadContext(types.WithTenantAPIKeyScope(parsed,
		types.TenantAPIKeyScope{KeyID: 1}), id)
	require.Error(t, err, "keyed callers cannot borrow the Web adapter")
	_, err = access.CheckWebPortalParsedDocument(types.WithExecutionTenant(read, 2), 1, "kb", id)
	require.Error(t, err)
}
