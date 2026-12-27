//go:build prb_manifest_postgres

package router

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	pgdriver "github.com/Tencent/WeKnora/internal/application/repository/retriever/postgres"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/mcpserver"
	fixture "github.com/Tencent/WeKnora/internal/testutil/prbmanifest"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

type prbHTTPContentStore struct {
	*repository.PortalPublishedManifestRepository
	after atomic.Bool
	f     *fixture.PostgresFixture
}

func (s *prbHTTPContentStore) ReadPortalManifestContent(ctx context.Context, r types.PortalManifestRequest, q types.PortalManifestContentQuery) (*types.PortalManifestContentPageResult, error) {
	p, err := s.PortalPublishedManifestRepository.ReadPortalManifestContent(ctx, r, q)
	if err == nil && s.after.Swap(false) {
		err = s.f.DB.WithContext(ctx).Exec("INSERT INTO knowledge_access_policies(knowledge_id,policy) VALUES(?,'deny')", q.DocumentID).Error
	}
	return p, err
}

type prbHTTPReply struct {
	Result struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	} `json:"result"`
	Error json.RawMessage `json:"error"`
}

func TestPRBManifestPostgresAuthenticatedHTTPAndRace(t *testing.T) {
	runManifestHTTP(t, true, false)
}

func TestPRBManifestPostgresNativeHTTPAndRace(t *testing.T) {
	// Independent schemas prevent a fatal HTTP assertion or a failed asset
	// mutation from hiding the other gate. A failed child still fails the parent.
	t.Run("asset_reads", func(t *testing.T) { runManifestHTTP(t, false, true) })
	runManifestHTTP(t, false, false)
}

func runManifestHTTP(t *testing.T, indexed, assetsOnly bool) {
	f := fixture.Open(t)
	f.SeedKB(t, "bulk", 2049)
	f.SeedKB(t, "small", 2048)
	f.SeedKB(t, "hidden", 1)
	f.Exec(t, "INSERT INTO feishu_private_kbs VALUES('hidden','other',99)")
	f.Exec(t, "INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content) VALUES('hidden-chunk',99,'hidden',?,'FORBIDDEN_HTTP_CANARY')", fixture.Doc("hidden", 1))
	doc := fixture.Doc("bulk", 1)
	f.Exec(t, `INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content,chunk_index) SELECT 'http-c-'||n,99,'bulk',?,'ordinary HTTP_BODY_'||n,n FROM generate_series(1,3)n`, doc)
	if indexed {
		f.Index(t)
	}
	store, err := repository.NewPortalPublishedManifestRepository(f.DB)
	require.NoError(t, err)
	content := &prbHTTPContentStore{PortalPublishedManifestRepository: store, f: f}
	old := repository.NewEnterpriseAccessRepository(f.DB)
	accounts := &repository.KnowHubPersonalUserVerifier{DB: f.DB}
	members := documentTestMembers{repo: repository.NewTenantMemberRepository(f.DB)}
	keyRepo := repository.NewTenantAPIKeyRepository(f.DB)
	manifest := &access.PortalManifestReader{Enabled: true, PublishedDefaults: true, MaxDocuments: 9886, Store: content, Employees: accounts}
	base, err := access.NewPortalManifestDocumentBase(manifest, members, keyRepo.(access.DocumentKeyScopeLookup), repository.NewKnowledgeBaseRepository(f.DB))
	require.NoError(t, err)
	manifest.Base = base
	public := access.NewEnterprisePublicReader(access.EnterprisePublicOptions{Enabled: true, PortalPublishedDefault: true}, old, accounts, repository.NewChunkRepository(f.DB))
	legacyBase := &access.LiveDocumentBaseVerifier{Members: members, Keys: keyRepo.(access.DocumentKeyScopeLookup), KBs: repository.NewKnowledgeBaseRepository(f.DB), EnterpriseScope: func(ctx context.Context, tenant uint64, kb string) error {
		grant, err := public.Authorize(ctx, kb)
		if err != nil {
			return err
		}
		if !grant.ResourceMatches(tenant, kb) {
			return access.ErrForbidden
		}
		return nil
	}}
	resolver := &access.PortalMCPResolver{Enabled: true, PublishedDefaults: true, Directory: old, Store: old, Employees: accounts, Manifest: manifest, Documents: access.NewDocumentReader(true, old, legacyBase, accounts), Public: public}
	driver := pgdriver.NewPostgresRetrieveEngineRepository(f.DB).(access.DocumentRetriever)
	s := &service.PortalMCPKnowledge{Resolver: resolver, Knowledge: repository.NewKnowledgeRepository(f.DB), Chunks: repository.NewChunkRepository(f.DB), Engine: func(context.Context, access.PortalKBDescriptor) (access.DocumentRetriever, error) { return driver, nil }, SearchCapabilities: func(context.Context, access.PortalKBDescriptor) ([]string, error) { return []string{"keyword"}, nil }}
	if assetsOnly {
		ctx := f.Context()
		loader := service.NewAssetResourceAccessLoader(
			f.DB, keyRepo, nil, nil, service.NewDocumentReadPolicy(false, nil), s,
		)
		auth := access.NewResourceAuthorizer(loader)
		ref := access.ResourceRef{TenantID: 99, KBID: "bulk", KnowledgeID: doc}
		refs := []access.ResourceRef{ref, {TenantID: 99, KBID: "small", KnowledgeID: fixture.Doc("small", 1)}}
		for _, op := range []types.ResourceOperation{types.ResourceRead, types.ResourceRetrieve} {
			grant, err := auth.AuthorizeBatch(ctx, op, refs)
			require.NoError(t, err)
			require.NoError(t, grant.Require(ctx, op, refs))
		}
		for _, op := range []types.ResourceOperation{types.ResourceDownload, types.ResourceEdit, types.ResourceTrash} {
			_, err := auth.AuthorizeBatch(ctx, op, refs[:1])
			require.Error(t, err)
		}
		for _, invalid := range []access.ResourceRef{
			{TenantID: 1, KBID: "bulk", KnowledgeID: doc},
			{TenantID: 99, KBID: "bulk", KnowledgeID: fixture.Doc("hidden", 1)},
			{TenantID: 99, KBID: "hidden", KnowledgeID: fixture.Doc("hidden", 1)},
		} {
			_, err := auth.AuthorizeBatch(ctx, types.ResourceRead, []access.ResourceRef{refs[1], invalid})
			require.Error(t, err)
		}
		grant, err := auth.AuthorizeBatch(ctx, types.ResourceRead, refs[:1])
		require.NoError(t, err)
		f.Exec(t, "UPDATE tenant_api_keys SET last_used_at=now(),updated_at=now() WHERE id=1")
		require.NoError(t, grant.Require(ctx, types.ResourceRead, refs[:1]))
		restricted := service.NewAssetResourceAccessLoader(
			f.DB, keyRepo, nil, nil, service.NewDocumentReadPolicy(true, nil), s,
		)
		_, err = access.NewResourceAuthorizer(restricted).AuthorizeBatch(ctx, types.ResourceRead, refs[:1])
		require.ErrorIs(t, err, access.ErrForbidden)
		f.Exec(t, "INSERT INTO knowledge_asset_lifecycles(tenant_id,knowledge_id,state) VALUES(99,?,'archived')", doc)
		require.Error(t, grant.Require(ctx, types.ResourceRead, refs[:1]))
		f.Exec(t, "DELETE FROM knowledge_asset_lifecycles")
		f.Exec(t, "INSERT INTO knowledge_access_policies(knowledge_id,policy) VALUES(?,'deny')", doc)
		require.Error(t, grant.Require(ctx, types.ResourceRead, refs[:1]))
		f.Exec(t, "DELETE FROM knowledge_access_policies")
		f.Exec(t, "INSERT INTO data_sources(id,tenant_id,knowledge_base_id,legacy_access_state) "+
			"VALUES('revoked-source',99,'bulk','revoked')")
		require.Error(t, grant.Require(ctx, types.ResourceRead, refs[:1]))
		f.Exec(t, "DELETE FROM data_sources")
		return
	}
	on := true
	cfg := &config.Config{Tenant: &config.TenantConfig{EnableRBAC: &on}, PersonalMCP: &config.PersonalMCPConfig{Enabled: true, PolicyReference: "PRB_SYNTHETIC_ONLY"}}
	g := gin.New()
	RegisterPersonalMCPRoutes(g, mcpserver.NewPersonalServer(true, s), documentTestTenants{repo: repository.NewTenantRepository(f.DB)}, documentTestUsers{repo: repository.NewUserRepository(f.DB)}, members, service.NewTenantAPIKeyService(keyRepo), cfg)
	server := httptest.NewServer(g)
	defer server.Close()
	client := server.Client()
	client.Timeout = 30 * time.Second
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	unauthenticated, err := client.Post(server.URL+"/api/v1/mcp/personal", "application/json", bytes.NewBufferString("{}"))
	require.NoError(t, err)
	require.NoError(t, unauthenticated.Body.Close())
	require.Equal(t, http.StatusUnauthorized, unauthenticated.StatusCode)
	request := func(tool string, args map[string]any) (int, []byte) {
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})
		r, err := http.NewRequestWithContext(t.Context(), "POST", server.URL+"/api/v1/mcp/personal", bytes.NewReader(raw))
		if err != nil {
			return 0, nil
		}
		r.Header.Set("Authorization", "Bearer "+f.Token)
		r.Header.Set("X-Tenant-ID", "1")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json")
		resp, err := client.Do(r)
		if err != nil {
			return 0, nil
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if closeErr := resp.Body.Close(); closeErr != nil {
			return 0, nil
		}
		if err != nil {
			return resp.StatusCode, nil
		}
		return resp.StatusCode, data
	}
	// Explicit KB denials happen before RPC dispatch. Validate the complete
	// neutral body without decoding it as an RPC result or logging its bytes.
	checkScopeDenied := func(tool string, args map[string]any) {
		t.Helper()
		if !t.Run(tool, func(t *testing.T) {
			status, data := request(tool, args)
			if stage := prbScopeDenialFailure(status, data); stage != "" {
				t.Fatalf("status=%d stage=%s", status, stage)
			}
		}) {
			t.FailNow()
		}
	}
	call := func(tool string, args map[string]any) (int, prbHTTPReply) {
		status, data := request(tool, args)
		var reply prbHTTPReply
		if json.Unmarshal(data, &reply) != nil {
			return status, prbHTTPReply{Error: json.RawMessage(`"invalid RPC JSON"`)}
		}
		return status, reply
	}
	check := func(tool string, args map[string]any, denied bool) prbHTTPReply {
		t.Helper()
		var reply prbHTTPReply
		if !t.Run(tool, func(t *testing.T) {
			var status int
			status, reply = call(tool, args)
			require.Equal(t, http.StatusOK, status)
			require.Empty(t, reply.Error)
			require.Equal(t, denied, reply.Result.IsError)
			require.NotEmpty(t, reply.Result.Content)
		}) {
			t.FailNow()
		}
		return reply
	}
	checkManifestCredentialBoundary(t, f, keyRepo, client, server.URL, doc)
	catalog := check("list_knowledge_bases", map[string]any{}, false)
	require.Contains(t, catalog.Result.Content[0].Text, `"bulk"`)
	require.Contains(t, catalog.Result.Content[0].Text, `"small"`)
	require.NotContains(t, catalog.Result.Content[0].Text, `"hidden"`)
	metadata := check("get_knowledge_base", map[string]any{"knowledge_base_id": "bulk"}, false)
	require.Contains(t, metadata.Result.Content[0].Text, "2049")
	page := check("list_documents", map[string]any{"knowledge_base_id": "bulk", "page": 1, "page_size": 100}, false)
	var first service.PortalMCPDocumentPage
	require.NoError(t, json.Unmarshal([]byte(page.Result.Content[0].Text), &first))
	require.Equal(t, 2049, first.Total)
	require.Len(t, first.Documents, 100)
	page = check("list_documents", map[string]any{"knowledge_base_id": "bulk", "page": 2, "page_size": 100}, false)
	var second service.PortalMCPDocumentPage
	require.NoError(t, json.Unmarshal([]byte(page.Result.Content[0].Text), &second))
	require.Len(t, second.Documents, 100)
	require.Less(t, first.Documents[99].DocumentID, second.Documents[0].DocumentID)
	check("search_documents", map[string]any{"knowledge_base_ids": []string{"bulk", "small"}, "query": "ordinary", "limit": 5}, false)
	if indexed {
		for _, tool := range []string{"search_knowledge", "grep_chunks"} {
			reply := check(tool, map[string]any{"knowledge_base_ids": []string{"bulk"}, "query": "ordinary", "mode": "keyword", "limit": 5}, false)
			require.Contains(t, reply.Result.Content[0].Text, "HTTP_BODY_")
			require.NotContains(t, reply.Result.Content[0].Text, "FORBIDDEN_HTTP_CANARY")
		}
	}
	read := check("read_document", map[string]any{"knowledge_id": doc, "offset": 0, "limit": 2}, false)
	require.Contains(t, read.Result.Content[0].Text, "HTTP_BODY_1")
	require.Contains(t, read.Result.Content[0].Text, "HTTP_BODY_2")
	require.NotContains(t, read.Result.Content[0].Text, "HTTP_BODY_3")
	matches := check("read_document", map[string]any{"knowledge_id": doc, "query": "HTTP_BODY_2", "limit": 10}, false)
	for _, text := range []string{"HTTP_BODY_1", "HTTP_BODY_2", "HTTP_BODY_3"} {
		require.Contains(t, matches.Result.Content[0].Text, text)
	}
	check("read_document", map[string]any{"knowledge_id": "foreign-secret"}, true)
	hidden := check("read_document", map[string]any{"knowledge_id": fixture.Doc("hidden", 1)}, true)
	for _, part := range hidden.Result.Content {
		require.NotContains(t, part.Text, "FORBIDDEN_HTTP_CANARY")
	}
	checkScopeDenied("search_documents", map[string]any{"knowledge_base_ids": []string{"bulk", "hidden"}, "query": "ordinary", "limit": 5})
	check("wiki_index", map[string]any{"knowledge_base_id": "bulk"}, true)
	// Real concurrent HTTP/auth/Resolve/body paths; run with -race in Linux CI.
	if !t.Run("concurrent_reads", func(t *testing.T) {
		var wg sync.WaitGroup
		failures := make(chan bool, 4)
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				status, reply := call("read_document", map[string]any{"knowledge_id": doc, "offset": 1, "limit": 1})
				failures <- status != 200 || reply.Result.IsError || len(reply.Result.Content) == 0
			}()
		}
		wg.Wait()
		close(failures)
		for failure := range failures {
			require.False(t, failure)
		}
	}) {
		t.FailNow()
	}
	manifest.Enabled = false
	checkScopeDenied("list_documents", map[string]any{"knowledge_base_id": "bulk"})
	check("list_documents", map[string]any{"knowledge_base_id": "small"}, false)
	manifest.Enabled = true
	content.after.Store(true)
	reply := check("read_document", map[string]any{"knowledge_id": doc}, true)
	for _, part := range reply.Result.Content {
		require.NotContains(t, part.Text, "HTTP_BODY_")
	}
	if !indexed {
		return
	}
	// Revocation during the first trusted consumer must stop final serialization.
	f.Exec(t, "DELETE FROM knowledge_access_policies")
	s.Consumers = []func(context.Context, []service.PortalMCPHit) error{func(ctx context.Context, _ []service.PortalMCPHit) error {
		return f.DB.WithContext(ctx).Exec("INSERT INTO kb_publication_policies(knowledge_base_id,policy) VALUES('bulk','deny')").Error
	}}
	reply = check("search_knowledge", map[string]any{"knowledge_base_ids": []string{"bulk"}, "query": "ordinary", "mode": "keyword", "limit": 5}, true)
	for _, part := range reply.Result.Content {
		require.NotContains(t, part.Text, "HTTP_BODY_")
	}
}

// Exercise the same published document with two valid credentials owned by
// Alice. Keep the original key untouched for the remaining race and fence tests.
func checkManifestCredentialBoundary(t *testing.T, f *fixture.PostgresFixture, repo interfaces.TenantAPIKeyRepository, client *http.Client, url, doc string) {
	t.Helper()
	hash := func(token string) string {
		sum := sha256.Sum256([]byte(token))
		return hex.EncodeToString(sum[:])
	}
	identity, ordinary, next := f.Token+"_identity", f.Token+"_ordinary", f.Token+"_rotated"
	f.Exec(t, `INSERT INTO tenant_api_keys(id,owner_user_id,key_hash,identity_only,personal_scope_mode,capabilities)
 VALUES(2,'alice',?,true,'fixed','[]')`, hash(identity))
	f.Exec(t, `INSERT INTO tenant_api_keys(id,owner_user_id,key_hash) VALUES(3,'alice',?)`, hash(ordinary))
	f.Exec(t, "INSERT INTO api_key_tenant_scopes(api_key_id,tenant_id) VALUES(3,1)")
	ctx := t.Context()
	keys := service.NewTenantAPIKeyService(repo)
	k, err := keys.AuthenticateAPIKey(ctx, identity)
	require.NoError(t, err)
	require.NoError(t, k.ValidatePersonalIdentityKey())
	for _, q := range []string{
		`UPDATE tenant_api_keys SET capabilities='["retrieve"]' WHERE id=2`,
		`UPDATE tenant_api_keys SET tenant_id=1 WHERE id=2`,
		`UPDATE tenant_api_keys SET personal_scope_mode='dynamic_all' WHERE id=2`,
	} {
		var pgErr *pgconn.PgError
		require.ErrorAs(t, f.DB.WithContext(ctx).Exec(q).Error, &pgErr)
		require.Equal(t, "23514", pgErr.Code)
		require.Equal(t, "chk_tenant_api_keys_identity_only", pgErr.ConstraintName)
	}
	raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "read_document", "arguments": map[string]any{"knowledge_id": doc, "offset": 0, "limit": 1}}})
	require.NoError(t, err)
	read := func(token, tenant string, want int) {
		t.Helper()
		// Never put a token, tenant or response body into a subtest name.
		if !t.Run("credential_read", func(t *testing.T) {
			req, err := http.NewRequestWithContext(
				ctx, http.MethodPost, url+"/api/v1/mcp/personal", bytes.NewReader(raw),
			)
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer "+token)
			if tenant != "" {
				req.Header.Set("X-Tenant-ID", tenant)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json")
			resp, err := client.Do(req)
			require.NoError(t, err)
			defer func() { require.NoError(t, resp.Body.Close()) }()
			data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
			require.NoError(t, err)
			require.Equal(t, want, resp.StatusCode)
			if want != http.StatusOK {
				require.False(t, bytes.Contains(data, []byte("HTTP_BODY_")))
				return
			}
			var reply prbHTTPReply
			require.NoError(t, json.Unmarshal(data, &reply))
			require.Empty(t, reply.Error)
			require.False(t, reply.Result.IsError)
			require.NotEmpty(t, reply.Result.Content)
			require.Contains(t, reply.Result.Content[0].Text, "HTTP_BODY_1")
		}) {
			t.FailNow()
		}
	}
	for _, tenant := range []string{"", "1", "99"} {
		read(identity, tenant, http.StatusUnauthorized)
	}
	read(ordinary, "1", http.StatusOK)
	read(ordinary, "", http.StatusOK)
	// The publication belongs to 99, but Alice cannot assume its caller identity.
	read(ordinary, "99", http.StatusForbidden)
	f.Exec(t, "UPDATE tenant_members SET deleted_at=now() WHERE user_id='alice' AND tenant_id=1")
	read(ordinary, "", http.StatusForbidden)
	read(ordinary, "1", http.StatusForbidden)
	f.Exec(t, "UPDATE tenant_members SET deleted_at=NULL WHERE user_id='alice' AND tenant_id=1")
	mutations := repo.(interfaces.UserMCPAPIKeyRepository)
	rotated, err := mutations.RotateUserMCPAPIKey(ctx, "alice", 3, hash(ordinary), hash(next), "synthetic", nil)
	require.NoError(t, err)
	require.False(t, rotated.IdentityOnly)
	read(ordinary, "1", http.StatusUnauthorized)
	read(next, "1", http.StatusOK)
	require.NoError(t, mutations.RevokeUserMCPAPIKey(ctx, "alice", 3))
	read(next, "1", http.StatusUnauthorized)
}
