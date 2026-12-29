package postgres_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	pgdriver "github.com/Tencent/WeKnora/internal/application/repository/retriever/postgres"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/application/service/retriever"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// The ordinary keyless Web service, one KB and six canonical synthetic docs.
// This uses the migrated disposable PostgreSQL fixture, never a production DSN.
func exerciseSmallWebDocumentBudget(t *testing.T, db *gorm.DB,
	resolver *access.WebWorkspaceAccessResolver, shares interfaces.KBShareService,
) {
	t.Helper()
	const kb = "web-small-budget"
	var originalEngines sql.NullString
	require.NoError(t, db.Raw("SELECT retriever_engines FROM tenants WHERE id=2").Row().Scan(&originalEngines))
	require.NoError(t, db.Exec(`INSERT INTO knowledge_bases
(id,name,tenant_id,creator_id,embedding_model_id,summary_model_id,type,indexing_strategy)
VALUES(?,'Synthetic budget',2,'reader','synthetic','synthetic','document',
'{"keyword_enabled":true,"vector_enabled":true}')`, kb).Error)
	// This child shares its parent's disposable DB. Restore its own rows and
	// tenant config before the parent's large/hybrid rank scenarios execute.
	t.Cleanup(func() {
		require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
			for _, table := range []string{"embeddings", "chunks", "knowledges"} {
				if err := tx.Exec("DELETE FROM "+table+" WHERE knowledge_base_id=?", kb).Error; err != nil {
					return err
				}
			}
			if err := tx.Exec("DELETE FROM knowledge_bases WHERE id=?", kb).Error; err != nil {
				return err
			}
			for _, table := range []string{"knowledge_content_clocks", "knowledge_base_content_clocks"} {
				if err := tx.Exec("DELETE FROM "+table+" WHERE knowledge_base_id=?", kb).Error; err != nil {
					return err
				}
			}
			for n := range 6 {
				if err := tx.Exec("DELETE FROM document_access_epochs WHERE knowledge_id=?",
					fmt.Sprintf("web-small-%d", n)).Error; err != nil {
					return err
				}
			}
			return tx.Exec("UPDATE tenants SET retriever_engines=? WHERE id=2", originalEngines).Error
		}))
	})
	require.NoError(t, db.Exec(`UPDATE tenants SET retriever_engines=? WHERE id=2`,
		`{"engines":[{"retriever_type":"keywords","retriever_engine_type":"postgres"},`+
			`{"retriever_type":"vector","retriever_engine_type":"postgres"}]}`).Error)
	for n := range 6 {
		doc, chunk := fmt.Sprintf("web-small-%d", n), fmt.Sprintf("web-small-chunk-%d", n)
		const text = "HTTP API Linux synthetic canonical original text"
		require.NoError(t, db.Exec(`INSERT INTO knowledges
(id,tenant_id,knowledge_base_id,type,title,source,file_name,parse_status,enable_status,channel)
VALUES(?,2,?,'url','Synthetic original','synthetic','original.txt','completed','enabled','web')`, doc, kb).Error)
		require.NoError(t, db.Exec(`INSERT INTO chunks
(id,tenant_id,knowledge_base_id,knowledge_id,content,chunk_type,is_enabled,chunk_index,start_at,end_at)
VALUES(?,2,?, ?,?,'text',true,0,0,0)`, chunk, kb, doc, text).Error)
		require.NoError(t, db.Exec(`INSERT INTO embeddings
(source_id,source_type,chunk_id,knowledge_id,knowledge_base_id,content,dimension,embedding,is_enabled)
VALUES(?,?,?,?,?,?,3,'[1,0,0]',true)`, chunk, types.ChunkSourceType, chunk, doc, kb, text).Error)
	}
	registry := retriever.NewRetrieveEngineRegistry(nil, nil)
	require.NoError(t, registry.Register(retriever.NewKVHybridRetrieveEngine(
		pgdriver.NewPostgresRetrieveEngineRepository(db), types.PostgresRetrieverEngineType)))
	rows := repository.NewKnowledgeRepository(db)
	search := service.NewWebDocumentSearchService(db, resolver, webRankUsers{db: db},
		webRankKBs{repo: repository.NewKnowledgeBaseRepository(db)}, webRankKnowledge{rows: rows}, rows,
		repository.NewChunkRepository(db), shares, repository.NewTenantRepository(db), webVectorModels{}, registry, nil)
	ctx := types.WithPrincipal(context.Background(), types.Principal{Type: types.PrincipalWebUser, ID: "reader"})
	ctx = types.WithCaller(ctx, types.Caller{UserID: "reader", TenantID: 2, Role: types.TenantRoleViewer})
	ctx = types.WithExecutionTenant(ctx, 2)
	_, keyed := types.TenantAPIKeyScopeFromContext(ctx)
	require.False(t, keyed)
	pool, err := db.DB()
	require.NoError(t, err)
	for n, query := range []string{"HTTP", "API", "HTTP", "API", "HTTP", "API", "Linux"} {
		t.Run(fmt.Sprintf("ordinary_single_kb_%d_%s", n, query), func(t *testing.T) {
			before := pool.Stats()
			traced := service.WithWebDocumentSearchDiagnostics(withWebStageEvidence(ctx, t, db),
				func(stage, class string) { t.Logf("synthetic failure stage=%s class=%s", stage, class) })
			started := time.Now()
			result, err := search.Search(traced, service.WebDocumentSearchRequest{
				Query: query, Scope: "current_kb", KBID: kb, Offset: 0, Limit: 30,
			})
			after := pool.Stats()
			t.Logf("synthetic Web current_kb elapsed=%s pool_max=%d open=%d inuse=%d waits=%d wait_duration=%s",
				time.Since(started), after.MaxOpenConnections, after.OpenConnections, after.InUse,
				after.WaitCount-before.WaitCount, after.WaitDuration-before.WaitDuration)
			require.NoError(t, err)
			t.Logf("synthetic coverage searched=%d failed=%d partial=%t reasons=%v", result.Meta.Searched,
				result.Meta.Failed, result.Meta.Partial, result.Meta.Reasons)
			require.Equal(t, 1, result.Meta.Searched)
			require.Zero(t, result.Meta.Failed)
			require.NotContains(t, result.Meta.Reasons, "timeout")
			require.Len(t, result.Documents, 6)
			for _, hit := range result.Documents {
				require.Equal(t, kb, hit.KBID)
				require.Equal(t, "body", hit.Match)
			}
		})
	}
}
