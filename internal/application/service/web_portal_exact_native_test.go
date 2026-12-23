//go:build anydoc && personal_exact_live

package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode"

	"github.com/Tencent/WeKnora/internal/application/access"
	pgretriever "github.com/Tencent/WeKnora/internal/application/repository/retriever/postgres"
	"github.com/Tencent/WeKnora/internal/application/service/retriever"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// Uses the existing actual parser/index/publisher fixture; successful receipt,
// manifest, resource bindings and output fingerprints are never manufactured.
func TestWebPortalParsedPersonalPublicationNative(t *testing.T) {
	exerciseNativeResumeWithFormat(t, false, false, nil, nativeResumeFormatOptions{
		Format: "docx", ReturnAfterPublication: true,
		ConfigureFixture: func(f *personalRecoveryFixture) { prepareWebPersonalSearchCatalog(t, f) },
		AssertPublished: func(f *personalRecoveryFixture, proof *personalExactDocument,
			receipt types.PersonalExactReceipt,
		) {
			require.NoError(t, f.db.Exec(`INSERT INTO tenants(id,name,status,created_at,updated_at)
VALUES(2,'Viewer workspace','active',now(),now())`).Error)
			require.NoError(t, f.db.Exec("UPDATE users SET tenant_id=2 WHERE id='B'").Error)
			require.NoError(t, f.db.Exec("DELETE FROM tenant_members WHERE user_id='B'").Error)
			require.NoError(
				t,
				f.db.Exec(
					"INSERT INTO tenant_members(user_id,tenant_id,role,status) VALUES('B',2,'viewer','active')",
				).Error,
			)
			viewer := types.WithPrincipal(context.Background(), types.Principal{Type: types.PrincipalWebUser, ID: "B"})
			viewer = types.WithCaller(viewer, types.Caller{UserID: "B", TenantID: 2, Role: types.TenantRoleViewer})
			viewer = types.WithExecutionTenant(viewer, 2)
			_, err := f.p.exactPublishedReadContext(viewer, proof.knowledge)
			require.Error(t, err, "ordinary admission cannot mint Portal-only authority")
			read, policy := webPortalExactTestBinding(viewer, t, proof.tenant, proof.kb, proof.knowledge)
			read, err = f.p.exactPublishedReadContext(read, proof.knowledge)
			require.NoError(t, err)
			require.Nil(t, read.Value(exactPublishedFileKey{}))
			var chunks []*types.Chunk
			err = types.ReadExactPublishedPage(read, proof.knowledge, func(page context.Context) error {
				var e error
				chunks, e = f.ks.chunkRepo.ListAllChunksByKnowledgeID(page, proof.tenant, proof.knowledge)
				return e
			})
			require.NoError(t, err)
			require.NotEmpty(t, chunks)
			var textChunk *types.Chunk
			for _, chunk := range chunks {
				if chunk.ChunkType == types.ChunkTypeText &&
					(textChunk == nil || chunk.ChunkIndex < textChunk.ChunkIndex ||
						chunk.ChunkIndex == textChunk.ChunkIndex && chunk.ID < textChunk.ID) {
					textChunk = chunk
				}
			}
			require.NotNil(t, textChunk, "canonical search and hit locators require an actual text chunk")
			require.False(
				t,
				types.LocalSourceContentRead(read),
				"strict native evidence does not use HTTP local-source admission",
			)
			words := strings.FieldsFunc(textChunk.Content, func(r rune) bool { return !unicode.IsLetter(r) })
			require.NotEmpty(t, words)
			var encodedVector string
			require.NoError(t, f.db.Table("embeddings").Select("embedding::text").
				Where("knowledge_id=? AND chunk_id=? AND embedding IS NOT NULL", proof.knowledge, textChunk.ID).
				Limit(1).Scan(&encodedVector).Error)
			var vector []float32
			require.NoError(t, json.Unmarshal([]byte(encodedVector), &vector))
			require.NotEmpty(t, vector)
			engine := retriever.NewKVHybridRetrieveEngine(pgretriever.NewPostgresRetrieveEngineRepository(f.db),
				types.PostgresRetrieverEngineType)
			summaryGroups, err := engine.Retrieve(read, types.RetrieveParams{
				Query: "Summary", KnowledgeBaseIDs: []string{proof.kb}, KnowledgeIDs: []string{proof.knowledge},
				TopK: 4, RetrieverType: types.KeywordsRetrieverType,
			})
			require.NoError(t, err)
			for _, group := range summaryGroups {
				require.NoError(t, group.Error)
				require.Empty(t, group.Results, "generated summaries are excluded from canonical original-text search")
			}
			for _, mode := range []types.RetrieverType{types.KeywordsRetrieverType, types.VectorRetrieverType} {
				groups, err := engine.Retrieve(read, types.RetrieveParams{
					Query: words[0], Embedding: vector,
					KnowledgeBaseIDs: []string{proof.kb}, KnowledgeIDs: []string{proof.knowledge},
					TopK: 4, RetrieverType: mode,
				})
				require.NoError(t, err)
				hits := 0
				for _, group := range groups {
					require.NoError(t, group.Error)
					for _, hit := range group.Results {
						require.Equal(t, proof.knowledge, hit.KnowledgeID)
						hits++
					}
				}
				require.Positive(t, hits, "strict native exact publication must return canonical text through hybrid")
			}

			// The older publishing fixture has no model-catalog implementation.
			// Supply the complete query-only adapter with the actual indexed model
			// identity and vector, while retaining the real parser and publication.
			var modelID string
			require.NoError(t, f.db.Table("knowledge_bases").Select("embedding_model_id").
				Where("id=? AND tenant_id=?", proof.kb, proof.tenant).Scan(&modelID).Error)
			require.NotEmpty(t, modelID)
			model := &types.Model{
				ID: modelID, TenantID: proof.tenant,
				Type: types.ModelTypeEmbedding, Status: types.ModelStatusActive,
			}
			model.Parameters.EmbeddingParameters.Dimension = len(vector)
			combined := actualWebPersonalSearchService(t, f, webPersonalQueryModels{
				model: model, query: webPersonalQueryVector{vector: vector},
			})
			combinedResult, err := combined.Search(
				viewer,
				WebDocumentSearchRequest{Query: words[0], Scope: "current_kb", KBID: proof.kb, Limit: 10},
			)
			require.NoError(t, err)
			require.NotEmpty(t, combinedResult.Documents)
			require.Equal(t, proof.knowledge, combinedResult.Documents[0].DocumentID)
			require.NotEmpty(t, combinedResult.Documents[0].Snippet)
			preview, err := combined.PreviewAt(viewer, proof.knowledge, textChunk.ID)
			require.NoError(t, err)
			require.NotEmpty(t, preview.Chunks)
			file, _, err := f.ks.GetKnowledgeFile(read, proof.knowledge)
			require.ErrorIs(t, err, types.ErrExactDocumentScope)
			require.Nil(t, file)
			_, err = access.ResolveKB(
				read,
				access.KBRequest{Caller: types.CallerFromContext(viewer)},
				&types.KnowledgeBase{ID: proof.kb, TenantID: proof.tenant},
				types.OrgRoleViewer,
				nil,
				nil,
			)
			require.Error(t, err, "parsed authority never becomes a KB grant")
			err = types.ReadExactPublishedPage(read, proof.knowledge, func(context.Context) error {
				return f.db.Exec("UPDATE tenant_members SET status='inactive' WHERE user_id='B' AND tenant_id=2").Error
			})
			require.Error(t, err, "caller membership revocation during parsed read cancels output")
			require.NoError(
				t,
				f.db.Exec("UPDATE tenant_members SET status='active' WHERE user_id='B' AND tenant_id=2").Error,
			)
			err = types.ReadExactPublishedPage(read, proof.knowledge, func(context.Context) error {
				policy.active = false
				return nil
			})
			require.Error(t, err, "revoke after selecting text cancels output")
			policy.active = true
			for _, mutation := range []string{
				"UPDATE task_pending_ops SET op='staging' WHERE scope='personal_exact_receipt_v1'",
				"UPDATE chunks SET content='changed'",
				"DELETE FROM resource_bindings",
			} {
				t.Run(mutation, func(t *testing.T) {
					tx := f.db.Begin()
					defer tx.Rollback()
					require.NoError(t, tx.Exec("SET LOCAL session_replication_role=replica").Error)
					require.NoError(t, tx.Exec(mutation).Error)
					personal, recovery := *f.s, *f.p
					personal.db = tx
					recovery.service = &personal
					_, err := recovery.exactPublishedReadContext(read, proof.knowledge)
					require.Error(t, err)
				})
			}
		},
	})
}
