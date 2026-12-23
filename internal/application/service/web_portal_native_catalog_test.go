package service

import (
	"context"
	"os"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	pgdriver "github.com/Tencent/WeKnora/internal/application/repository/retriever/postgres"
	"github.com/Tencent/WeKnora/internal/application/service/retriever"
	"github.com/Tencent/WeKnora/internal/models/embedding"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

// Install actual policy/epoch schemas BEFORE creating a serving receipt. These
// are fixture metadata additions; no published fingerprint or schema constraint
// is weakened to make a later read pass.
func prepareWebPersonalSearchCatalog(t *testing.T, f *personalRecoveryFixture) {
	t.Helper()
	// The original recovery fixture intentionally has minimal metadata tables.
	// The actual Web resolver also reads full tenant/config and version fields.
	require.NoError(t, f.db.AutoMigrate(&types.Tenant{}, &types.KnowledgeBase{}))
	for _, migration := range []string{"003034_enterprise_publication", "003035_document_access"} {
		data, err := os.ReadFile("../../../migrations/versioned/" + migration + ".up.sql")
		require.NoError(t, err)
		require.NoError(t, f.db.Exec(string(data)).Error)
	}
	for _, ddl := range []string{
		`ALTER TABLE tenants ADD COLUMN IF NOT EXISTS name text DEFAULT 'Native fixture',
ADD COLUMN IF NOT EXISTS retriever_engines jsonb DEFAULT
'{"engines":[{"retriever_engine_type":"postgres","retriever_type":"keywords"},
{"retriever_engine_type":"postgres","retriever_type":"vector"}]}'`,
		`ALTER TABLE knowledge_bases ADD COLUMN IF NOT EXISTS name text DEFAULT 'Published native fixture',
ADD COLUMN IF NOT EXISTS type text DEFAULT 'document', ADD COLUMN IF NOT EXISTS is_temporary bool DEFAULT false,
ADD COLUMN IF NOT EXISTS embedding_model_id text DEFAULT 'web-fixture-embedding',
ADD COLUMN IF NOT EXISTS indexing_strategy jsonb DEFAULT '{"keyword_enabled":true,"vector_enabled":true}',
ADD COLUMN IF NOT EXISTS vector_store_id text`,
		`CREATE TABLE IF NOT EXISTS feishu_private_kbs(kb_id text PRIMARY KEY,owner_id text NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS tenant_portal_configs(tenant_id bigint PRIMARY KEY,status text)`,
		`INSERT INTO tenant_portal_configs VALUES(1,'published')
ON CONFLICT(tenant_id) DO UPDATE SET status='published'`,
		`CREATE TABLE IF NOT EXISTS organizations(id text PRIMARY KEY,deleted_at timestamptz)`,
		`CREATE TABLE IF NOT EXISTS organization_tenant_members(organization_id text,tenant_id bigint,role text)`,
		`CREATE TABLE IF NOT EXISTS kb_shares(id text PRIMARY KEY,knowledge_base_id text,source_tenant_id bigint,
organization_id text,shared_by_user_id text,permission text,deleted_at timestamptz)`,
	} {
		require.NoError(t, f.db.Exec(ddl).Error)
	}
	require.NoError(t, f.db.Exec(`UPDATE tenants SET
name=COALESCE(NULLIF(name,''),'Native fixture'),created_at=COALESCE(created_at,now()),
updated_at=COALESCE(updated_at,now()),retriever_engines=
'{"engines":[{"retriever_engine_type":"postgres","retriever_type":"keywords"},
{"retriever_engine_type":"postgres","retriever_type":"vector"}]}'::jsonb`).Error)
	require.NoError(t, f.db.Exec(`UPDATE knowledge_bases SET
name=COALESCE(NULLIF(name,''),'Published native fixture'),type=COALESCE(NULLIF(type,''),'document'),
is_temporary=COALESCE(is_temporary,false),
embedding_model_id=COALESCE(NULLIF(embedding_model_id,''),'web-fixture-embedding'),
indexing_strategy=COALESCE(indexing_strategy,'{"keyword_enabled":true,"vector_enabled":true}'::jsonb),
created_at=COALESCE(created_at,now()),updated_at=COALESCE(updated_at,now())`).Error)
}

type webPersonalQueryModels struct {
	interfaces.ModelService
	model *types.Model
	query embedding.Embedder
}

func (m webPersonalQueryModels) GetModelByID(_ context.Context, id string) (*types.Model, error) {
	if m.model == nil || m.model.ID != id {
		return nil, access.ErrForbidden
	}
	return m.model, nil
}

func (m webPersonalQueryModels) GetEmbeddingModelForTenant(_ context.Context, id string,
	tenant uint64,
) (embedding.Embedder, error) {
	if m.model == nil || m.model.ID != id || m.model.TenantID != tenant {
		return nil, access.ErrForbidden
	}
	return m.query, nil
}

type webPersonalQueryVector struct {
	embedding.Embedder
	vector []float32
}

type webPersonalUsers struct {
	interfaces.UserService
	lookup webDocIntegrationUsers
}

func (u webPersonalUsers) GetUserByID(ctx context.Context, id string) (*types.User, error) {
	return u.lookup.GetUserByID(ctx, id)
}

func (e webPersonalQueryVector) Embed(context.Context, string) ([]float32, error) {
	return append([]float32(nil), e.vector...), nil
}

func actualWebPersonalSearchService(t *testing.T, f *personalRecoveryFixture,
	models interfaces.ModelService,
) *WebDocumentSearchService {
	t.Helper()
	f.ks.personalRecovery = f.p
	users := webDocIntegrationUsers{f.db}
	ws := access.NewWebWorkspaceAccessResolver(users, webDocIntegrationMembers{f.db}, webDocIntegrationTenants{f.db})
	registry := retriever.NewRetrieveEngineRegistry(nil, nil)
	require.NoError(t, registry.Register(retriever.NewKVHybridRetrieveEngine(
		pgdriver.NewPostgresRetrieveEngineRepository(f.db), types.PostgresRetrieverEngineType)))
	rows := repository.NewKnowledgeRepository(f.db)
	return NewWebDocumentSearchService(f.db, ws, webPersonalUsers{lookup: users}, webDocIntegrationKBs{
		repo: repository.NewKnowledgeBaseRepository(f.db),
	}, f.ks, rows, f.ks.chunkRepo, nil, repository.NewTenantRepository(f.db), models, registry, nil)
}
