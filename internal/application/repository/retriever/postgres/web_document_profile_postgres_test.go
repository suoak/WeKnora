package postgres_test

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	pgdriver "github.com/Tencent/WeKnora/internal/application/repository/retriever/postgres"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/application/service/retriever"
	projectdb "github.com/Tencent/WeKnora/internal/database"
	"github.com/Tencent/WeKnora/internal/testutil/feishulegacy"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type webPGUsers struct{ db *gorm.DB }

func (r webPGUsers) GetUserByID(ctx context.Context, id string) (*types.User, error) {
	var row types.User
	err := r.db.WithContext(ctx).Where("id=?", id).Take(&row).Error
	return &row, err
}

type webPGMembers struct{ db *gorm.DB }

func (r webPGMembers) GetMembership(ctx context.Context, user string, tenant uint64) (*types.TenantMember, error) {
	var row types.TenantMember
	err := r.db.WithContext(ctx).
		Where("user_id=? AND tenant_id=? AND deleted_at IS NULL", user, tenant).
		Take(&row).
		Error
	return &row, err
}

func (r webPGMembers) ListByUser(ctx context.Context, user string) ([]*types.TenantMember, error) {
	var rows []*types.TenantMember
	err := r.db.WithContext(ctx).Where("user_id=? AND deleted_at IS NULL", user).Find(&rows).Error
	return rows, err
}

type webPGTenants struct{ db *gorm.DB }

func (r webPGTenants) GetTenantsByIDs(ctx context.Context, ids []uint64) (map[uint64]*types.Tenant, error) {
	var rows []*types.Tenant
	err := r.db.WithContext(ctx).Where("id IN ?", ids).Find(&rows).Error
	result := map[uint64]*types.Tenant{}
	for _, row := range rows {
		result[row.ID] = row
	}
	return result, err
}

// A real migrated, disposable Linux ParadeDB database, actual membership/org
// share evaluators, canonical rows and the actual keyword/vector driver.
func TestWebTextCanonicalMemberAndSharedPostgres(t *testing.T) {
	dsn := feishulegacy.PrivateDSN(t)
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(filepath.Clean(filepath.Join(cwd, "../../../../.."))))
	migrationErr := projectdb.RunMigrationsWithOptions(dsn, projectdb.MigrationOptions{})
	require.NoError(t, os.Chdir(cwd))
	require.NoError(t, migrationErr)
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	installWebWirePool(t, db)
	db = types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(db))
	exec := func(sql string, args ...any) { require.NoError(t, db.Exec(sql, args...).Error) }
	for _, tenant := range []uint64{1, 2, 3} {
		exec("INSERT INTO tenants(id,name,business,status) VALUES(?,'Web namespace','synthetic','active')", tenant)
	}
	for _, u := range []struct {
		id     string
		tenant uint64
	}{{"reader", 1}, {"sharer", 3}, {"source-owner", 3}} {
		exec("INSERT INTO users(id,username,email,password_hash,tenant_id,is_active) VALUES(?,?,?,'synthetic',?,true)",
			u.id, u.id, u.id+"@invalid.test", u.tenant)
	}
	exec(`INSERT INTO tenant_members(user_id,tenant_id,role,status) VALUES
('reader',1,'viewer','active'),('reader',2,'viewer','active'),('sharer',3,'admin','active')`)
	for _, kb := range []struct {
		id     string
		tenant uint64
	}{{"member", 2}, {"shared", 3}, {"unrelated", 3}} {
		exec(`INSERT INTO knowledge_bases(id,name,tenant_id,creator_id,embedding_model_id,summary_model_id,type)
VALUES(?,?,?,'source-owner','synthetic','synthetic','document')`, kb.id, kb.id, kb.tenant)
	}
	require.NoError(
		t,
		db.Create(&types.Organization{ID: "org", Name: "Organization", OwnerID: "sharer", OwnerTenantID: 3}).Error,
	)
	for _, m := range []types.OrganizationTenantMember{
		{ID: "source-org", OrganizationID: "org", TenantID: 3, Role: types.OrgRoleAdmin},
		{ID: "recipient-org", OrganizationID: "org", TenantID: 2, Role: types.OrgRoleViewer},
	} {
		require.NoError(t, db.Create(&m).Error)
	}
	require.NoError(
		t,
		db.Create(&types.KnowledgeBaseShare{
			ID: "share", KnowledgeBaseID: "shared", OrganizationID: "org",
			SharedByUserID: "sharer", SourceTenantID: 3, Permission: types.OrgRoleViewer,
		}).Error,
	)
	// Keep persisted body evidence independent of punctuated document identities:
	// the orthogonal keyword/vector cases must not match ID punctuation tokens.
	canonicalBodies := map[string]string{
		"member-url":      "needle persisted original amber document",
		"member-file_url": "needle persisted original blue document",
		"shared-url":      "needle persisted original cedar document",
		"shared-file_url": "needle persisted original dune document",
	}
	for _, kb := range []struct {
		id     string
		tenant uint64
	}{{"member", 2}, {"shared", 3}} {
		for _, kind := range []string{"url", "file_url"} {
			id := kb.id + "-" + kind
			body := canonicalBodies[id]
			require.NotEmpty(t, body)
			exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,type,title,source,file_name,
parse_status,enable_status,channel) VALUES(?,?,?,?,'Original title','synthetic',?,'completed','enabled','web')`,
				id, kb.tenant, kb.id, kind, id+".txt")
			exec(`INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content,context_header,
chunk_type,content_revision,is_enabled,chunk_index,start_at,end_at) VALUES(?,?,?,?,?,'','text',1,true,0,0,0)`,
				id+"-chunk", kb.tenant, kb.id, id, body)
			// A valid writer title-prefix is reconstructed from the current row.
			// Stale and arbitrary enriched bodies have more lexical occurrences,
			// but must never consume the only authorized TopK slot.
			for index, text := range []string{
				"needle needle needle stale canary", "needle needle arbitrary enrichment",
				"Original title\n" + body,
			} {
				chunk := id + "-chunk"
				if index < 2 {
					chunk = id + "-bad-" + strconv.Itoa(index)
					exec(`INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content,context_header,
chunk_type,content_revision,is_enabled,chunk_index,start_at,end_at)
VALUES(?,?,?,?,'different current canonical text','','text',1,true,?,0,0)`,
						chunk, kb.tenant, kb.id, id, index+1)
				}
				exec(`INSERT INTO embeddings(source_id,source_type,chunk_id,knowledge_id,knowledge_base_id,
content,dimension,embedding,is_enabled) VALUES(?,?,?,?,?,?,3,'[1,0,0]',true)`,
					chunk, types.ChunkSourceType, chunk, id, kb.id, text)
			}
		}
	}
	store := repository.NewEnterpriseAccessRepository(db)
	users := webPGUsers{db}
	resolver := access.NewWebWorkspaceAccessResolver(users, webPGMembers{db}, webPGTenants{db})
	ctx := types.WithPrincipal(context.Background(), types.Principal{Type: types.PrincipalWebUser, ID: "reader"})
	ctx = types.WithCaller(ctx, types.Caller{UserID: "reader", TenantID: 1, Role: types.TenantRoleViewer})
	ctx = types.WithExecutionTenant(ctx, 1)
	ws, err := resolver.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces})
	require.NoError(t, err)
	require.False(t, ws.AllowsTenant(3))
	lookup := store.WebMemberPolicyLookup(ws, 2)
	memberKB, err := lookup.GetKnowledgeBaseByIDOnly(ctx, "member")
	require.NoError(t, err)
	rows := repository.NewKnowledgeRepository(db)
	scope, err := access.NewWebKnowledgeReadScope(ctx, ws, []*types.KnowledgeBase{memberKB}, lookup, nil, rows)
	require.NoError(t, err)
	member, err := access.NewWebMemberTextTarget(ctx, scope, memberKB, store)
	require.NoError(t, err)
	shares := service.NewKBShareService(repository.NewKBShareRepository(db), repository.NewOrganizationRepository(db),
		repository.NewKnowledgeBaseRepository(db), rows, repository.NewChunkRepository(db), nil)
	sharedGrant, err := access.ResolveWebSharedRead(
		ctx,
		ws,
		2,
		&types.KnowledgeBase{ID: "shared", TenantID: 3, Type: "document"},
		store.WebSharedPolicyLookup(),
		shares,
		nil,
	)
	require.NoError(t, err)
	shared, err := sharedGrant.TextTarget(ctx, store)
	require.NoError(t, err)
	driver := retriever.NewKVHybridRetrieveEngine(pgdriver.NewPostgresRetrieveEngineRepository(db),
		types.PostgresRetrieverEngineType)
	for _, target := range []*access.WebTextTarget{member, shared} {
		for _, kind := range []string{"url", "file_url"} {
			id := target.Descriptor().ID + "-" + kind
			read, err := target.ParsedDocumentContext(ctx, id)
			require.NoError(t, err)
			require.Equal(t, types.CallerFromContext(ctx), types.CallerFromContext(read))
			require.Nil(t, read.Value(types.KBGrantsContextKey))
			for _, mode := range []types.RetrieverType{types.KeywordsRetrieverType, types.VectorRetrieverType} {
				groups, err := driver.Retrieve(
					read,
					types.RetrieveParams{
						Query: "needle", Embedding: []float32{1, 0, 0},
						KnowledgeBaseIDs: []string{
							target.Descriptor().ID,
						}, KnowledgeIDs: []string{id}, TopK: 1, RetrieverType: mode,
					},
				)
				require.NoError(t, err)
				count := 0
				for _, group := range groups {
					require.NoError(t, group.Error)
					for _, hit := range group.Results {
						count++
						require.Equal(t, id, hit.KnowledgeID)
						require.Equal(t, canonicalBodies[id], hit.Content)
					}
				}
				require.Equal(t, 1, count, "real native SQL must admit the canonical URL body before TopK")
			}
			// Reusing the target on a distinct Config cannot run a source query.
			foreign := retriever.NewKVHybridRetrieveEngine(
				pgdriver.NewPostgresRetrieveEngineRepository(db.Session(&gorm.Session{})),
				types.PostgresRetrieverEngineType,
			)
			_, err = foreign.Retrieve(
				read,
				types.RetrieveParams{
					Query: "needle", KnowledgeBaseIDs: []string{target.Descriptor().ID},
					KnowledgeIDs: []string{id}, TopK: 1, RetrieverType: types.KeywordsRetrieverType,
				},
			)
			require.ErrorIs(t, err, access.ErrDocumentFilterDenied)
		}
	}
	// Public publication grants retain their original file/manual whitelist.
	exec(`INSERT INTO tenant_portal_configs(tenant_id,status,display_name,created_by,updated_by)
VALUES(2,'published','Public','sharer','sharer')`)
	public := &access.WebPortalPublicResolver{
		Enabled: true, Directory: store, Store: store, Users: users,
		Employees: &repository.KnowHubWebUserEmployeeVerifier{DB: db},
	}
	publicGrant, err := public.ResolveKnowledgeBase(ctx, "member")
	require.NoError(t, err)
	require.Empty(t, publicGrant.DocumentIDs())
	_, err = publicGrant.ParsedDocumentContext(ctx, "member-url")
	require.ErrorIs(t, err, access.ErrForbidden)
	t.Run("small_current_kb_web_budget", func(t *testing.T) {
		exerciseSmallWebDocumentBudget(t, db, resolver, shares)
	})
	exerciseWebRankAlternativeRevocation(ctx, t, db, resolver, shares)
	t.Run("rank_exhausted_alternative", func(t *testing.T) {
		exerciseWebRankExhaustedAlternative(ctx, t, db, resolver, shares)
	})
	exerciseWebEvaluationCandidates(ctx, t, db, ws, shared)
	exerciseLargeWebDocumentRank(ctx, t, db, resolver, shares)
	exerciseLargeWebVectorRank(ctx, t, db, resolver, shares)

	for _, change := range []struct{ name, mutate, restore string }{
		{
			"recipient_membership", `UPDATE tenant_members SET status='disabled'
WHERE user_id='reader' AND tenant_id=2`,
			`UPDATE tenant_members SET status='active' WHERE user_id='reader' AND tenant_id=2`,
		},
		{
			"share", `UPDATE kb_shares SET deleted_at=now() WHERE id='share'`,
			`UPDATE kb_shares SET deleted_at=NULL WHERE id='share'`,
		},
		{
			"source_sharer", `UPDATE tenant_members SET status='disabled' WHERE user_id='sharer' AND tenant_id=3`,
			`UPDATE tenant_members SET status='active' WHERE user_id='sharer' AND tenant_id=3`,
		},
		{
			"organization", `UPDATE organizations SET deleted_at=now() WHERE id='org'`,
			`UPDATE organizations SET deleted_at=NULL WHERE id='org'`,
		},
		{
			"private_owner", `INSERT INTO feishu_private_kbs(kb_id,owner_id) VALUES('shared','source-owner')`,
			`DELETE FROM feishu_private_kbs WHERE kb_id='shared'`,
		},
		{
			"document_move", `UPDATE knowledges SET knowledge_base_id='unrelated' WHERE id='shared-url'`,
			`UPDATE knowledges SET knowledge_base_id='shared' WHERE id='shared-url'`,
		},
		{
			"document_delete", `UPDATE knowledges SET deleted_at=now() WHERE id='shared-url'`,
			`UPDATE knowledges SET deleted_at=NULL WHERE id='shared-url'`,
		},
	} {
		t.Run(change.name, func(t *testing.T) {
			require.NoError(t, shared.CheckDocumentID(ctx, "shared-url"))
			exec(change.mutate)
			require.Error(
				t,
				shared.CheckDocumentID(ctx, "shared-url"),
				"fresh output proof must discard previously read bodies",
			)
			exec(change.restore)
		})
	}
	// An explicit restricted policy without both current subject grants stays
	// closed; no filename or shared-KB permission can act as a body grant.
	exec(`INSERT INTO knowledge_access_policies(knowledge_id,state,policy,content_class,source_acl_state,
resource_version,revision,proposed_by,updated_by)
VALUES('shared-url','pending_review','restricted','ordinary','local','',1,'sharer','sharer')`)
	require.Error(t, shared.CheckDocumentID(ctx, "shared-url"))
}
