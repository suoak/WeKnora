package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	pgdriver "github.com/Tencent/WeKnora/internal/application/repository/retriever/postgres"
	"github.com/Tencent/WeKnora/internal/application/service/retriever"
	"github.com/Tencent/WeKnora/internal/database"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/testutil/feishulegacy"
	"github.com/Tencent/WeKnora/internal/types"
	secutils "github.com/Tencent/WeKnora/internal/utils"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Adapted read-only from 42 overlay SHA256 f91f7dd46ac48cfb549ffeaf15056f90c5a08a580abba0eb2ef9609625c2fb2b.
// This independent GitLab increment is a test only. It uses the original full migrator, PostgreSQL
// native BM25/halfvec, production Web adapters and synthetic identities.
func Test148MigratedPostgresGitLabRootlessBody(t *testing.T) {
	dsn := feishulegacy.PrivateDSN(t)
	// Pin the synthetic tenant's default adapter to the native PG fixture.
	t.Setenv("RETRIEVE_DRIVER", "postgres")
	cwd, err := os.Getwd()
	require.NoError(t, err)
	root := cwd
	for {
		if _, err := os.Stat(filepath.Join(root, "go.mod")); err == nil {
			break
		}
		next := filepath.Dir(root)
		require.NotEqual(t, root, next)
		root = next
	}
	require.NoError(t, os.Chdir(root))
	err = database.RunMigrationsWithOptions(dsn, database.MigrationOptions{})
	require.NoError(t, os.Chdir(cwd))
	require.NoError(t, err)
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	f := fixture.Seed(t, db)
	exec := func(sql string, args ...any) { t.Helper(); require.NoError(t, db.Exec(sql, args...).Error) }
	// The keyword is absent from every title/filename, so a hit proves body retrieval.
	const keyword = "bodyonlytoken148"
	const body = "ordinary bodyonlytoken148 native indexed text"
	t.Setenv("SSRF_WHITELIST", "127.0.0.1,::1,localhost")
	secutils.ResetSSRFWhitelistForTest()
	t.Cleanup(secutils.ResetSSRFWhitelistForTest)
	contentDigest := sha256.Sum256([]byte(body))
	version := hex.EncodeToString(contentDigest[:])
	var readableVersion atomic.Value
	readableVersion.Store(version)
	var permission atomic.Int32
	permission.Store(http.StatusOK)
	var sourceHeads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "synthetic-token", r.Header.Get("PRIVATE-TOKEN"))
		switch r.URL.Path {
		case "/api/v4/user":
			_, _ = fmt.Fprint(w, `{"id":7,"state":"active"}`)
		case "/api/v4/projects/1317":
			_, _ = fmt.Fprint(w, `{"id":1317,"default_branch":"master"}`)
		default:
			require.Equal(t, http.MethodHead, r.Method)
			sourceHeads.Add(1)
			w.Header().Set("X-Gitlab-Content-Sha256", readableVersion.Load().(string))
			w.WriteHeader(int(permission.Load()))
		}
	}))
	defer server.Close()
	config, err := json.Marshal(map[string]any{
		"type": "gitlab", "credentials": map[string]string{"base_url": server.URL, "access_token": "synthetic-token"},
		"settings": map[string]any{
			"projects": []any{map[string]any{"project_id": "1317", "ref": "master", "paths": []string{"docs"}}},
		},
	})
	require.NoError(t, err)
	metadata := map[string]string{
		"datasource_id": "web148-gitlab", "external_id": "ordinary-candidate:web148-doc",
		"sink_external_id": "gitlab:synthetic:1317:master:docs/readme.md",
		"sink_protocol":    "ordinary-v1", "sink_previous_id": "",
		"gitlab_project_id": "1317", "gitlab_ref": "master",
		"gitlab_path": "docs/readme.md", "gitlab_content_sha256": version,
	}
	metaJSON, err := json.Marshal(metadata)
	require.NoError(t, err)

	for _, sql := range []string{
		`INSERT INTO knowledge_bases(id,name,tenant_id,type,embedding_model_id,summary_model_id,` +
			`indexing_strategy)
 VALUES('web148-kb','ordinary fixture',99,'document','synthetic','synthetic',
 '{"keyword_enabled":true,"vector_enabled":false,"wiki_enabled":true,"graph_enabled":false}')`,
		`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,type,title,source,file_name,` +
			`parse_status,
 enable_status,channel,summary_status,pending_subtasks_count)
 VALUES('web148-doc',99,'web148-kb','file','ordinary title','synthetic-local','ordinary.txt',
 'finalizing','enabled','web','completed',1)`,
		`INSERT INTO task_pending_ops(tenant_id,task_type,scope,scope_id,dedup_key,op,payload)
 VALUES(99,'wiki:ingest','knowledge_base','web148-kb','web148-doc','ingest',
 '{"knowledge_id":"web148-doc","op":"ingest","attempt":1}')`,
	} {
		exec(sql)
	}
	// Full migrations own the native table/index. Never create a second BM25
	// index on the same relation (ParadeDB refuses that with XX000).
	var bm25Indexes int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM pg_indexes WHERE tablename='embeddings' AND `+
		`indexdef ILIKE '%USING bm25%'`).Scan(&bm25Indexes).Error)
	require.Greater(t, bm25Indexes, int64(0), "reuse the formal native BM25 index")
	for _, stage := range []string{"docreader", "chunking", "embedding", "postprocess"} {
		exec(`INSERT INTO knowledge_processing_spans(span_id,knowledge_id,attempt,parent_span_id,`+
			`kind,name,status)
 VALUES(?,'web148-doc',1,'','stage',?,'done')`, "web148-"+stage, stage)
	}
	exec(`INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content,chunk_type,`+
		`index_status,
 content_revision,is_enabled,chunk_index,start_at,end_at)
 VALUES('web148-chunk',99,'web148-kb','web148-doc',?,'text','ready',1,true,0,0,100)`, body)
	exec(`INSERT INTO embeddings(source_id,source_type,chunk_id,knowledge_id,knowledge_base_id,`+
		`content,
 dimension,embedding,is_enabled) VALUES('web148-chunk',0,'web148-chunk','web148-doc','web148-kb',?,`+
		`3,'[1,0,0]',true)`, body)
	exec(`UPDATE knowledge_processing_spans SET output='{"wiki_slot_owned":true}' WHERE ` +
		`knowledge_id='web148-doc' AND name='postprocess'`)
	exec(`INSERT INTO data_sources(id,tenant_id,knowledge_base_id,name,type,config,status,`+
		`legacy_access_state)
 VALUES('web148-gitlab',99,'web148-kb','synthetic GitLab','gitlab',?::jsonb,'error','active')`, string(config))
	exec(`UPDATE knowledges SET channel='gitlab',file_hash='synthetic-source-version',`+
		`file_path='synthetic/source',metadata=?::jsonb
 WHERE id='web148-doc'`, string(metaJSON))
	dispatch := types.KnowledgeDispatch{
		PayloadVersion: 1, SourceID: "web148-gitlab", ExternalID: metadata["external_id"],
		AttemptID: "immutable-dispatch-attempt", Revision: "synthetic-source-version",
		Task: types.DocumentProcessPayload{
			TenantID: 99, KnowledgeBaseID: "web148-kb", KnowledgeID: "web148-doc",
			FilePath: "synthetic/source", DispatchID: "document-web148-doc", Attempt: 1,
		},
	}
	dispatchJSON, err := json.Marshal(dispatch)
	require.NoError(t, err)
	exec(`INSERT INTO task_pending_ops(tenant_id,task_type,scope,scope_id,dedup_key,op,payload)
 VALUES(99,'document:process','knowledge_dispatch','web148-doc','document-web148-doc','completed',?::jsonb)`,
		string(dispatchJSON))
	receipt := types.OrdinarySinkReceipt{
		TenantID: 99, KnowledgeBaseID: "web148-kb", DataSourceID: "web148-gitlab",
		ExternalID: metadata["sink_external_id"], KnowledgeID: "web148-doc",
	}
	receiptJSON, err := json.Marshal(receipt)
	require.NoError(t, err)
	keyJSON, err := json.Marshal([]string{"99", "web148-kb", "web148-gitlab", receipt.ExternalID})
	require.NoError(t, err)
	exec(`INSERT INTO task_pending_ops(tenant_id,task_type,scope,scope_id,dedup_key,op,payload)
 VALUES(99,'source_accept','ordinary_sink','web148-gitlab',?,'accepted',?::jsonb)`,
		uuid.NewSHA1(uuid.NameSpaceURL, keyJSON).String(), string(receiptJSON))
	rows := repository.NewKnowledgeRepository(db)
	users := webDocIntegrationUsers{db}
	ws := access.NewWebWorkspaceAccessResolver(users, webDocIntegrationMembers{db}, webDocIntegrationTenants{db})
	shares := NewKBShareService(repository.NewKBShareRepository(db), repository.NewOrganizationRepository(db),
		repository.NewKnowledgeBaseRepository(db), rows, repository.NewChunkRepository(db), nil)
	registry := retriever.NewRetrieveEngineRegistry(nil, nil)
	driver := retriever.NewKVHybridRetrieveEngine(
		pgdriver.NewPostgresRetrieveEngineRepository(db), types.PostgresRetrieverEngineType,
	)
	require.NoError(t, registry.Register(driver))
	a := &webDocumentAdapters{
		workspaces: ws, store: f.Store,
		kbs:       webDocIntegrationKBs{repo: repository.NewKnowledgeBaseRepository(db)},
		knowledge: webDocIntegrationKnowledge{rows: rows}, rows: rows, chunks: repository.NewChunkRepository(db),
		shares: shares, tenants: repository.NewTenantRepository(db), registry: registry,
	}
	a.public = &access.WebPortalPublicResolver{
		Enabled: true, Directory: f.Store, Store: f.Store, Users: users,
		Employees: &repository.KnowHubWebUserEmployeeVerifier{DB: db},
	}
	svc := &WebDocumentSearchService{resolve: a.resolve, preview: a.previewDocument, project: a.projectContentTimes}
	member := fixture.Web("B", 99)
	request := WebDocumentSearchRequest{Query: keyword, Scope: "current_kb", KBID: "web148-kb", Limit: 10}
	assertUnchanged := func() {
		t.Helper()
		var status string
		var pending int
		require.NoError(t, db.Raw(
			"SELECT parse_status,pending_subtasks_count FROM knowledges WHERE id='web148-doc'",
		).Row().Scan(&status, &pending))
		require.Equal(t, "finalizing", status)
		require.Equal(t, 1, pending)
		var count int64
		require.NoError(t, db.Table("task_pending_ops").Where("dedup_key='web148-doc'").Count(&count).Error)
		require.EqualValues(t, 1, count)
		var tasks int64
		require.NoError(t, db.Table("task_pending_ops").Count(&tasks).Error)
		require.EqualValues(t, 3, tasks, "search/preview create no work or paid task")
	}
	noBody := func(t *testing.T, ctx context.Context) {
		t.Helper()
		result, err := svc.Search(ctx, request)
		if err == nil {
			require.Empty(t, result.Documents)
		}
		preview, err := svc.Preview(ctx, "web148-doc")
		if err == nil {
			require.Empty(t, preview.Chunks)
		}
	}
	t.Run("rootless_gitlab_member_body_and_preview", func(t *testing.T) {
		before := sourceHeads.Load()
		result, err := svc.Search(member, request)
		require.NoError(t, err)
		require.EqualValues(t, 4, sourceHeads.Load()-before, "initial, final, pre-clock and post-clock source batches")
		require.Len(t, result.Documents, 1)
		require.Equal(t, "web148-doc", result.Documents[0].DocumentID)
		require.Equal(t, "body", result.Documents[0].Match)
		require.Contains(t, result.Documents[0].Snippet, keyword)
		preview, err := svc.PreviewAt(member, "web148-doc", "web148-chunk")
		require.NoError(t, err)
		require.NotEmpty(t, preview.Chunks)
		require.Contains(t, preview.Chunks[0].Snippet, keyword)
		var roots int64
		require.NoError(t, db.Table("knowledge_processing_spans").
			Where("knowledge_id='web148-doc' AND kind='root'").Count(&roots).Error)
		require.Zero(t, roots)
		assertUnchanged()
	})
	for _, change := range []string{"version", "permission", "upstream_error"} {
		for _, entry := range []string{"search", "preview"} {
			t.Run("clock_io_"+change+"_"+entry, func(t *testing.T) {
				invoked := false
				counted := &webClockRows{
					KnowledgeRepository: rows, reader: rows.(repository.ContentTimeRepository),
					after: func() {
						invoked = true
						switch change {
						case "version":
							readableVersion.Store(strings.Repeat("b", 64))
						case "permission":
							permission.Store(http.StatusForbidden)
						case "upstream_error":
							permission.Store(http.StatusInternalServerError)
						}
					},
				}
				a.rows = counted
				defer func() { a.rows = rows; readableVersion.Store(version); permission.Store(http.StatusOK) }()
				if entry == "search" {
					result, err := svc.Search(member, request)
					require.NoError(t, err)
					require.Empty(t, result.Documents)
					require.Contains(t, result.Meta.Reasons, "revoked_or_changed")
				} else {
					preview, err := svc.Preview(member, "web148-doc")
					require.Error(t, err)
					require.Nil(t, preview)
				}
				require.True(t, invoked, "change must occur after a successful pre-clock source proof")
				assertUnchanged()
			})
		}
	}
	if t.Failed() {
		t.FailNow()
	}
	t.Run("public_cannot_borrow_member_readiness", func(t *testing.T) { noBody(t, fixture.Web("A", 1)) })
	t.Run("share_cannot_borrow_member_readiness", func(t *testing.T) {
		require.NoError(t, db.Create(&types.Organization{
			ID: "web148-org", Name: "synthetic", OwnerID: "B", OwnerTenantID: 99,
		}).Error)
		for _, row := range []types.OrganizationTenantMember{
			{ID: "web148-source", OrganizationID: "web148-org", TenantID: 99, Role: types.OrgRoleAdmin},
			{ID: "web148-recipient", OrganizationID: "web148-org", TenantID: 1, Role: types.OrgRoleViewer},
		} {
			require.NoError(t, db.Create(&row).Error)
		}
		require.NoError(t, db.Create(&types.KnowledgeBaseShare{
			ID: "web148-share", KnowledgeBaseID: "web148-kb", OrganizationID: "web148-org",
			SharedByUserID: "B", SourceTenantID: 99, Permission: types.OrgRoleViewer,
		}).Error)
		noBody(t, fixture.Web("A", 1))
	})
	t.Run("mcp_cannot_borrow_member_readiness", func(t *testing.T) {
		noBody(t, fixture.Key("B", 99, 6, false))
		// Keep this refusal independent of the connector-error rollout gate.
		exec(`UPDATE data_sources SET status='active' WHERE id='web148-gitlab'`)
		defer exec(`UPDATE data_sources SET status='error' WHERE id='web148-gitlab'`)
		// A bare driver call has no Portal scope and is not an MCP entry point.
		// Exercise the production PersonalMCP composition and its document set.
		portal := publishedServiceM7(t, f)
		require.NotNil(t, portal)
		BindPortalMCPAdapters(portal, repository.NewKnowledgeBaseRepository(db),
			repository.NewTenantRepository(db), NewModelService(repository.NewModelRepository(db),
				repository.NewKnowledgeBaseRepository(db), nil, nil, nil, nil), registry, nil)
		key := fixture.Key("B", 99, 6, false)
		targets, err := portal.Resolve(key, []string{"web148-kb"})
		require.NoError(t, err)
		require.Len(t, targets, 1, "live Key and membership must reach the requested KB")
		require.NotContains(t, targets[0].DocumentIDs(), "web148-doc")
		result, err := portal.Search(key, []string{"web148-kb"}, keyword, "keyword", 10)
		require.NoError(t, err)
		require.Empty(t, result.Results)
		require.Zero(t, result.Failed, "an unavailable retriever is not proof of isolation")
		content, err := portal.ReadDocument(key, "web148-doc")
		require.Error(t, err)
		require.Empty(t, content)
		assertUnchanged()
	})
	t.Run("missing_source_digest_is_not_backfilled_from_head", func(t *testing.T) {
		exec(`UPDATE knowledges SET metadata=metadata-'gitlab_content_sha256' WHERE id='web148-doc'`)
		defer exec(`UPDATE knowledges SET metadata=?::jsonb WHERE id='web148-doc'`, string(metaJSON))
		for _, state := range []string{"completed", "attention"} {
			t.Run(state, func(t *testing.T) {
				exec(`UPDATE task_pending_ops SET op=? WHERE scope='knowledge_dispatch'`, state)
				defer exec(`UPDATE task_pending_ops SET op='completed' WHERE scope='knowledge_dispatch'`)
				before := sourceHeads.Load()
				noBody(t, member)
				require.Equal(t, before, sourceHeads.Load(),
					"missing history must not be replaced with a current HEAD observation")
				var present bool
				require.NoError(t, db.Raw(
					`SELECT metadata ? 'gitlab_content_sha256' FROM knowledges WHERE id='web148-doc'`,
				).Scan(&present).Error)
				require.False(t, present, "read-only denial must not backfill metadata")
				assertUnchanged()
			})
		}
	})
	t.Run("dispatch_state_not_confirmed", func(t *testing.T) {
		exec(`UPDATE task_pending_ops SET op='attention' WHERE scope='knowledge_dispatch'`)
		defer exec(`UPDATE task_pending_ops SET op='completed' WHERE scope='knowledge_dispatch'`)
		noBody(t, member)
	})
	t.Run("historical_source_quarantine_is_not_erased", func(t *testing.T) {
		exec(`INSERT INTO task_pending_ops(tenant_id,task_type,scope,scope_id,dedup_key,op,payload)
 VALUES(99,'wiki:document_skip','wiki_document_skip','web148-kb','web148-doc','skipped',` +
			`'{"reason":"ordinary_version_superseded"}')`)
		defer exec(`DELETE FROM task_pending_ops WHERE scope='wiki_document_skip'`)
		noBody(t, member)
	})
	for _, change := range []string{
		"live_version_changed", "live_permission_revoked", "source_revoked", "source_configuration_changed",
	} {
		t.Run(change, func(t *testing.T) {
			invoked := false
			svc.project = func(ctx context.Context, hits []WebDocumentHit) ([]WebDocumentHit, []string) {
				invoked = true
				switch change {
				case "live_version_changed":
					readableVersion.Store(strings.Repeat("b", 64))
				case "live_permission_revoked":
					permission.Store(http.StatusForbidden)
				case "source_revoked":
					exec(`UPDATE data_sources SET legacy_access_state='revoked' WHERE id='web148-gitlab'`)
				case "source_configuration_changed":
					exec(`UPDATE data_sources SET config=jsonb_set(config,'{settings,projects}',` +
						`'[]') WHERE id='web148-gitlab'`)
				}
				return a.projectContentTimes(ctx, hits)
			}
			defer func() {
				svc.project = a.projectContentTimes
				readableVersion.Store(version)
				permission.Store(http.StatusOK)
				exec(`UPDATE data_sources SET legacy_access_state='active',config=?::jsonb WHERE `+
					`id='web148-gitlab'`, string(config))
			}()
			result, err := svc.Search(member, request)
			require.True(t, invoked)
			if err == nil {
				require.Empty(t, result.Documents)
			}
			noBody(t, member)
		})
	}
	t.Run("version_replaced_before_output", func(t *testing.T) {
		invoked := false
		svc.project = func(ctx context.Context, hits []WebDocumentHit) ([]WebDocumentHit, []string) {
			invoked = true
			exec("UPDATE chunks SET content='replacement bytes' WHERE id='web148-chunk'")
			return a.projectContentTimes(ctx, hits)
		}
		defer func() {
			svc.project = a.projectContentTimes
			exec("UPDATE chunks SET content=? WHERE id='web148-chunk'", body)
		}()
		result, err := svc.Search(member, request)
		require.True(t, invoked)
		if err == nil {
			require.Empty(t, result.Documents)
		}
		noBody(t, member)
	})
	t.Run("membership_revoked_before_output", func(t *testing.T) {
		invoked := false
		svc.project = func(ctx context.Context, hits []WebDocumentHit) ([]WebDocumentHit, []string) {
			invoked = true
			exec("UPDATE tenant_members SET status='inactive' WHERE user_id='B' AND tenant_id=99")
			return a.projectContentTimes(ctx, hits)
		}
		defer func() {
			svc.project = a.projectContentTimes
			exec("UPDATE tenant_members SET status='active' WHERE user_id='B' AND tenant_id=99")
		}()
		result, err := svc.Search(member, request)
		require.True(t, invoked)
		if err == nil {
			require.Empty(t, result.Documents)
		}
		noBody(t, member)
	})
	for _, channel := range []string{"web", "gitlab"} {
		t.Run(channel+"_preview_rejects_noncanonical_body", func(t *testing.T) {
			exec(`UPDATE knowledges SET channel=? WHERE id='web148-doc'`, channel)
			if channel == "web" {
				exec(`INSERT INTO knowledge_processing_spans(span_id,knowledge_id,attempt,` +
					`parent_span_id,kind,name,status,output)
 VALUES('web148-proof-root','web148-doc',1,'','root','knowledge_processing','done',` +
					`'{"wiki_slot_owned":true}')`)
			}
			t.Cleanup(func() {
				exec(`UPDATE knowledges SET channel='gitlab' WHERE id='web148-doc'`)
				exec(`DELETE FROM knowledge_processing_spans WHERE span_id='web148-proof-root'`)
				exec(`UPDATE chunks SET content=? WHERE id='web148-chunk'`, body)
			})
			preview, err := svc.Preview(member, "web148-doc")
			require.NoError(t, err, "prove this channel is admitted before mutation")
			require.NotEmpty(t, preview.Chunks)
			t.Run("changed_before_preview", func(t *testing.T) {
				exec(`UPDATE chunks SET content='replacement bytes' WHERE id='web148-chunk'`)
				defer exec(`UPDATE chunks SET content=? WHERE id='web148-chunk'`, body)
				preview, err := svc.Preview(member, "web148-doc")
				require.Error(t, err)
				require.Nil(t, preview, "neither metadata nor replacement body may escape")
			})
			t.Run("changed_during_preview", func(t *testing.T) {
				const callback = "web148:replace-preview-body"
				changed := false
				require.NoError(t, db.Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
					if !changed && tx.Statement.Table == "chunks" {
						changed = true
						exec(`UPDATE chunks SET content='replacement bytes' WHERE id='web148-chunk'`)
					}
				}))
				defer func() {
					require.NoError(t, db.Callback().Query().Remove(callback))
					exec(`UPDATE chunks SET content=? WHERE id='web148-chunk'`, body)
				}()
				preview, err := svc.Preview(member, "web148-doc")
				require.True(t, changed, "mutation must occur after an actual chunk read")
				require.Error(t, err)
				require.Nil(t, preview)
			})
			assertUnchanged()
		})
	}
	assertUnchanged()
}
