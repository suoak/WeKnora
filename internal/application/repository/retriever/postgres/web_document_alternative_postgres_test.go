package postgres_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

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

func exerciseWebRankAlternativeRevocation(ctx context.Context, t *testing.T, db *gorm.DB,
	resolver *access.WebWorkspaceAccessResolver, shares interfaces.KBShareService,
) {
	t.Helper()
	require.NoError(t, db.Exec(`UPDATE tenants SET retriever_engines=? WHERE id=2`,
		`{"engines":[{"retriever_type":"keywords","retriever_engine_type":"postgres"}]}`).Error)
	require.NoError(t, db.Exec(`UPDATE knowledge_bases SET indexing_strategy=? WHERE id='member'`,
		`{"keyword_enabled":true,"vector_enabled":false}`).Error)
	require.NoError(t, db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,type,title,source,
file_name,parse_status,enable_status,channel) VALUES('public-alternative',2,'member','file','Original',
'synthetic','original.txt','completed','enabled','web')`).Error)
	require.NoError(t, db.Exec(`INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content,
chunk_type,is_enabled,chunk_index,start_at,end_at) VALUES('public-alternative-chunk',2,'member',
'public-alternative','alternateproofneedle','text',true,0,0,length('alternateproofneedle'))`).Error)
	require.NoError(t, db.Exec(`INSERT INTO embeddings(source_id,source_type,chunk_id,knowledge_id,
knowledge_base_id,content,dimension,embedding,is_enabled) VALUES('public-alternative-chunk',?,
'public-alternative-chunk','public-alternative','member','alternateproofneedle',3,'[0,1,0]',true)`,
		types.ChunkSourceType).Error)
	registry := retriever.NewRetrieveEngineRegistry(nil, nil)
	require.NoError(t, registry.Register(retriever.NewKVHybridRetrieveEngine(
		pgdriver.NewPostgresRetrieveEngineRepository(db), types.PostgresRetrieverEngineType)))
	rows := repository.NewKnowledgeRepository(db)
	search := service.NewWebDocumentSearchService(db, resolver, webRankUsers{db: db},
		webRankKBs{repo: repository.NewKnowledgeBaseRepository(db)}, webRankKnowledge{rows: rows}, rows,
		repository.NewChunkRepository(db), shares, repository.NewTenantRepository(db), nil, registry, nil)
	var revoked atomic.Bool
	var mutationError error
	callback := "web_rank_alternative_revocation"
	require.NoError(t, db.Callback().Row().After("gorm:row").Register(callback, func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "web_lexical") && revoked.CompareAndSwap(false, true) {
			mutationError = db.Exec(`UPDATE tenant_members SET status='disabled'
WHERE user_id='reader' AND tenant_id=2`).Error
		}
	}))
	defer func() {
		_ = db.Callback().Row().Remove(callback)
		require.NoError(t, db.Exec(`UPDATE tenant_members SET status='active'
WHERE user_id='reader' AND tenant_id=2`).Error)
	}()
	result, err := search.Search(service.WithWebDocumentSearchDiagnostics(ctx, func(stage, class string) {
		t.Logf("synthetic alternative failure stage=%s class=%s", stage, class)
	}), service.WebDocumentSearchRequest{Query: "alternateproofneedle", Scope: "current_kb", KBID: "member", Limit: 10})
	require.NoError(t, mutationError)
	require.True(t, revoked.Load(), "real rank SQL must cross the revocation boundary")
	require.NoError(t, err)
	require.Len(t, result.Documents, 1, "a fresh independent public proof preserves the permitted body")
	require.Equal(t, "public-alternative", result.Documents[0].DocumentID)
	require.Equal(t, "alternateproofneedle", result.Documents[0].Snippet)
}
