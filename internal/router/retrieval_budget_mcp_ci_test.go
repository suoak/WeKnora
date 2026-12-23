//go:build sqlite_fts5

package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	pgdriver "github.com/Tencent/WeKnora/internal/application/repository/retriever/postgres"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/application/service/retriever"
	"github.com/Tencent/WeKnora/internal/config"
	projectdb "github.com/Tencent/WeKnora/internal/database"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/mcpserver"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/testutil/feishulegacy"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const ci195KB = "ci-195-kb"

type ci195DB struct {
	db     *gorm.DB
	models interfaces.ModelService
	reg    interfaces.RetrieveEngineRegistry
	keys   interfaces.TenantAPIKeyService
	cfg    *config.Config
}

func ciNewPostgres(t *testing.T) *ci195DB {
	t.Helper()
	dsn := feishulegacy.PrivateDSN(t)
	cwd, err := os.Getwd()
	require.NoError(t, err)
	root := filepath.Clean(filepath.Join(cwd, "../.."))
	require.NoError(t, os.Chdir(root))
	migrationErr := projectdb.RunMigrations(dsn)
	require.NoError(t, os.Chdir(cwd))
	require.NoError(t, migrationErr)
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })

	f := fixture.Seed(t, db)
	f.PreparePublished(t)
	models := service.NewModelService(repository.NewModelRepository(db), repository.NewKnowledgeBaseRepository(db), nil, nil, nil, nil)
	driver := pgdriver.NewPostgresRetrieveEngineRepository(db)
	registry := retriever.NewRetrieveEngineRegistry(nil, nil)
	require.NoError(t, registry.Register(retriever.NewKVHybridRetrieveEngine(driver, types.PostgresRetrieverEngineType)))
	require.NoError(t, db.Exec(`UPDATE tenants SET retriever_engines='[{"retriever_type":"keywords","retriever_engine_type":"postgres"},{"retriever_type":"vector","retriever_engine_type":"postgres"}]' WHERE id IN (1,99)`).Error)
	on := true
	cfg := &config.Config{
		Tenant: &config.TenantConfig{EnableRBAC: &on},
		PersonalMCP: &config.PersonalMCPConfig{
			Enabled:         true,
			PolicyReference: "CI_SYNTHETIC_ISOLATED_195",
			Concurrency: config.PersonalMCPConcurrencyConfig{
				GlobalLimit: 1, UserLimit: 1, QueueLimit: 2, UserQueueLimit: 2, WaitTimeoutMs: 100,
				ProtocolLimit: 2, ProtocolUserLimit: 2, StreamLimit: 2, StreamUserLimit: 2,
			},
		},
	}
	keys := service.NewTenantAPIKeyService(repository.NewTenantAPIKeyRepository(db))
	require.NoError(t, db.Exec("SELECT setval(pg_get_serial_sequence('tenant_api_keys','id'),(SELECT max(id) FROM tenant_api_keys))").Error)
	return &ci195DB{db: db, models: models, reg: registry, keys: keys, cfg: cfg}
}

type ci195Retriever struct {
	started chan struct{}
	errs    chan error
	once    sync.Once
}

func (r *ci195Retriever) EngineType() types.RetrieverEngineType {
	return types.PostgresRetrieverEngineType
}

func (r *ci195Retriever) Retrieve(ctx context.Context, _ types.RetrieveParams) ([]*types.RetrieveResult, error) {
	r.once.Do(func() { close(r.started) })
	<-ctx.Done()
	select {
	case r.errs <- ctx.Err():
	default:
	}
	return nil, ctx.Err()
}

func seedCI195Docs(t *testing.T, db *gorm.DB) {
	t.Helper()
	require.NoError(t, db.Exec(`INSERT INTO knowledge_bases
		(id,name,tenant_id,embedding_model_id,summary_model_id,type)
		VALUES(?,?,99,'synthetic','synthetic','document')`, ci195KB, ci195KB).Error)
	docs := make([]*types.Knowledge, 0, 195)
	chunks := make([]*types.Chunk, 0, 195)
	updated := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 195; i++ {
		id := fmt.Sprintf("ci195-doc-%03d", i)
		docs = append(docs, &types.Knowledge{
			ID: id, TenantID: 99, KnowledgeBaseID: ci195KB, Type: "manual",
			Title: fmt.Sprintf("CI195 Document %03d", i), Source: "synthetic-ci",
			FileName: id + ".txt", FileType: "txt", ParseStatus: types.ParseStatusCompleted,
			EnableStatus: "enabled", Channel: "web", CreatedAt: updated, UpdatedAt: updated,
		})
		chunks = append(chunks, &types.Chunk{
			ID: id + "-chunk", TenantID: 99, KnowledgeBaseID: ci195KB, KnowledgeID: id,
			Content: fmt.Sprintf("SYNTHETIC_195_APPROVED_%03d", i), ChunkType: "text",
			IsEnabled: true, ChunkIndex: 0, ContentRevision: 1,
		})
	}
	require.NoError(t, db.CreateInBatches(docs, 50).Error)
	require.NoError(t, db.CreateInBatches(chunks, 50).Error)
}

func ciResultText(result *mcp.CallToolResult) string {
	if result == nil {
		return ""
	}
	var b strings.Builder
	for _, content := range result.Content {
		if text, ok := content.(mcp.TextContent); ok {
			b.WriteString(text.Text)
		}
	}
	return b.String()
}

func ciNewPersonalServer(t *testing.T, d *ci195DB) (*service.PortalMCPKnowledge, *httptest.Server, *mcpserver.PersonalServer) {
	t.Helper()
	members := documentTestMembers{repo: repository.NewTenantMemberRepository(d.db)}
	s := service.NewPortalPersonalKnowledge(d.cfg, d.db, members,
		repository.NewTenantAPIKeyRepository(d.db),
		repository.NewKnowledgeBaseRepository(d.db),
		repository.NewTenantRepository(d.db),
		repository.NewKnowledgeRepository(d.db),
		repository.NewChunkRepository(d.db),
		d.models, d.reg, nil, nil, nil)
	require.NotNil(t, s)
	personal := mcpserver.NewConfiguredPersonalServer(d.cfg, s)
	require.NotNil(t, personal)
	g := gin.New()
	g.Use(legacyReadScopeMiddleware(nil))
	RegisterPersonalMCPRoutes(g, personal,
		documentTestTenants{repo: repository.NewTenantRepository(d.db)},
		documentTestUsers{repo: repository.NewUserRepository(d.db)},
		members, d.keys, d.cfg)
	server := httptest.NewServer(g)
	t.Cleanup(server.Close)
	return s, server, personal
}

func ciPersonalClient(t *testing.T, serverURL, token string) *client.Client {
	t.Helper()
	c, err := client.NewStreamableHttpClient(serverURL+"/api/v1/mcp/personal",
		transport.WithHTTPHeaders(map[string]string{
			"Authorization": "Bearer " + token,
			"X-Tenant-ID":   "1",
		}))
	require.NoError(t, err)
	require.NoError(t, c.Start(context.Background()))
	_, err = c.Initialize(context.Background(), mcp.InitializeRequest{
		Params: mcp.InitializeParams{
			ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
			Capabilities:    mcp.ClientCapabilities{},
			ClientInfo:      mcp.Implementation{Name: "ci-195-real-client", Version: "1.0.0"},
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestRetrievalBudgetMCPCI195RealPostgres(t *testing.T) {
	d := ciNewPostgres(t)
	seedCI195Docs(t, d.db)
	key, err := d.keys.CreateAPIKey(context.Background(), interfaces.TenantAPIKeyCreateRequest{
		PersonalScopeMode: "dynamic_all", ScopeType: types.APIKeyScopeUserMCP,
		OwnerUserID: "A", Name: "ci-195-real-key", ClientType: types.MCPClientGeneric,
		Capabilities: []string{"retrieve", "enterprise_retrieve"},
		TenantScopes: []types.APIKeyTenantScope{{TenantID: 1, KBScopeMode: types.APIKeyKBScopeAll}},
	})
	require.NoError(t, err)
	s, server, _ := ciNewPersonalServer(t, d)
	require.NotNil(t, s)
	c := ciPersonalClient(t, server.URL, key.Token)

	listed, err := c.ListTools(context.Background(), mcp.ListToolsRequest{})
	require.NoError(t, err)
	var toolNames []string
	for _, tool := range listed.Tools {
		toolNames = append(toolNames, tool.Name)
	}
	require.Contains(t, toolNames, "list_documents")
	require.Contains(t, toolNames, "read_document")
	require.NotContains(t, toolNames, "ask")

	seen := map[string]bool{}
	var total int
	for page := 1; page <= 2; page++ {
		result, callErr := c.CallTool(context.Background(), mcp.CallToolRequest{
			Params: mcp.CallToolParams{Name: "list_documents", Arguments: map[string]any{
				"knowledge_base_id": ci195KB, "page": page, "page_size": 100,
			}},
		})
		require.NoError(t, callErr)
		require.NotNil(t, result)
		require.False(t, result.IsError, ciResultText(result))
		var payload struct {
			Total     int `json:"total"`
			Documents []struct {
				KnowledgeID string `json:"knowledge_id"`
			} `json:"documents"`
		}
		require.NoError(t, json.Unmarshal([]byte(ciResultText(result)), &payload))
		require.NotContains(t, ciResultText(result), fixture.Canary)
		total = payload.Total
		if page == 1 {
			require.Len(t, payload.Documents, 100)
		} else {
			require.Len(t, payload.Documents, 95)
		}
		for _, doc := range payload.Documents {
			require.False(t, seen[doc.KnowledgeID], "duplicate document page identity %s", doc.KnowledgeID)
			seen[doc.KnowledgeID] = true
		}
	}
	require.Equal(t, 195, total)
	require.Len(t, seen, 195)
	for i := 0; i < 195; i++ {
		require.True(t, seen[fmt.Sprintf("ci195-doc-%03d", i)])
	}

	read, err := c.CallTool(context.Background(), mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "read_document", Arguments: map[string]any{
			"knowledge_id": "ci195-doc-194",
		}},
	})
	require.NoError(t, err)
	require.False(t, read.IsError, ciResultText(read))
	require.Contains(t, ciResultText(read), "SYNTHETIC_195_APPROVED_194")
	require.NotContains(t, ciResultText(read), fixture.Canary)

	require.NoError(t, d.keys.(interfaces.UserMCPAPIKeyService).RevokeUserMCPAPIKey(context.Background(), "A", key.APIKey.ID))
	revoked, revokeErr := c.CallTool(context.Background(), mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "list_documents", Arguments: map[string]any{
			"knowledge_base_id": ci195KB,
		}},
	})
	if revokeErr != nil {
		require.ErrorIs(t, revokeErr, transport.ErrAuthorizationRequired)
	} else {
		require.True(t, revoked.IsError, "revoked key must not list documents")
		require.NotContains(t, ciResultText(revoked), "ci195-doc-000")
	}
}

func TestRetrievalBudgetMCPCIDeadline429RealAuth(t *testing.T) {
	d := ciNewPostgres(t)
	seedCI195Docs(t, d.db)
	key, err := d.keys.CreateAPIKey(context.Background(), interfaces.TenantAPIKeyCreateRequest{
		PersonalScopeMode: "dynamic_all", ScopeType: types.APIKeyScopeUserMCP,
		OwnerUserID: "A", Name: "ci-deadline-key", ClientType: types.MCPClientGeneric,
		Capabilities: []string{"retrieve", "enterprise_retrieve"},
		TenantScopes: []types.APIKeyTenantScope{{TenantID: 1, KBScopeMode: types.APIKeyKBScopeAll}},
	})
	require.NoError(t, err)
	s, server, _ := ciNewPersonalServer(t, d)
	require.NotNil(t, s)
	retriever := &ci195Retriever{started: make(chan struct{}), errs: make(chan error, 4)}
	s.Engine = func(context.Context, access.PortalKBDescriptor) (access.DocumentRetriever, error) {
		return retriever, nil
	}
	s.SearchCapabilities = func(context.Context, access.PortalKBDescriptor) ([]string, error) {
		return []string{"keyword", "semantic", "hybrid"}, nil
	}
	s.Embed = func(ctx context.Context, _ access.PortalKBDescriptor, _ string) ([]float32, error) {
		return []float32{1, 0, 0}, nil
	}
	c := ciPersonalClient(t, server.URL, key.Token)

	// First request blocks in server-side retrieval. A concurrent request for
	// the same user exceeds the single-slot admission and must get 429 with
	// Retry-After, not hang or bypass auth.
	reqCtx, reqCancel := context.WithCancel(context.Background())
	reqResult := make(chan error, 1)
	go func() {
		_, callErr := c.CallTool(reqCtx, mcp.CallToolRequest{
			Params: mcp.CallToolParams{Name: "search_knowledge", Arguments: map[string]any{
				"query": "PUBLIC", "mode": "semantic", "knowledge_base_ids": []string{ci195KB},
			}},
		})
		reqResult <- callErr
	}()
	select {
	case <-retriever.started:
	case <-time.After(10 * time.Second):
		reqCancel()
		t.Fatal("real authenticated Personal MCP request did not reach server-side retrieval")
	}

	raw, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "list_documents", "arguments": map[string]any{"knowledge_base_id": ci195KB}},
	})
	require.NoError(t, err)
	httpReq, err := http.NewRequest(http.MethodPost, server.URL+"/api/v1/mcp/personal", bytes.NewReader(raw))
	require.NoError(t, err)
	httpReq.Header.Set("Authorization", "Bearer "+key.Token)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json, text/event-stream")
	httpResp, err := http.DefaultClient.Do(httpReq)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, httpResp.Body)
	_ = httpResp.Body.Close()
	require.Equal(t, http.StatusTooManyRequests, httpResp.StatusCode)
	require.NotEmpty(t, httpResp.Header.Get("Retry-After"))
	require.Equal(t, "concurrency_limited", httpResp.Header.Get("X-KnowHub-Error-Code"))

	// Cancel the real client request; the blocked retrieval context must
	// observe cancellation and the request must return a context error.
	reqCancel()
	select {
	case err := <-reqResult:
		require.Error(t, err, "cancelled real MCP client request must return an error")
	case <-time.After(10 * time.Second):
		t.Fatal("blocked MCP client request did not return after cancellation")
	}
	select {
	case err := <-retriever.errs:
		require.Error(t, err, "server-side retrieval context must be cancelled")
	case <-time.After(10 * time.Second):
		t.Fatal("server-side retrieval context was not cancelled")
	}
}

type ciAskKBService struct {
	interfaces.KnowledgeBaseService
	kbs map[string]*types.KnowledgeBase
}

func (s *ciAskKBService) GetKnowledgeBaseByIDOnly(_ context.Context, id string) (*types.KnowledgeBase, error) {
	if kb := s.kbs[id]; kb != nil {
		return kb, nil
	}
	return nil, fmt.Errorf("not found")
}
func (s *ciAskKBService) ListKnowledgeBases(ctx context.Context) ([]*types.KnowledgeBase, error) {
	tenant, _ := types.TenantIDFromContext(ctx)
	out := make([]*types.KnowledgeBase, 0)
	for _, kb := range s.kbs {
		if tenant == 0 || kb.TenantID == tenant {
			out = append(out, kb)
		}
	}
	return out, nil
}

type ciAskAgentService struct {
	interfaces.CustomAgentService
	agents map[string]*types.CustomAgent
}

func (s *ciAskAgentService) GetAgentByID(_ context.Context, id string) (*types.CustomAgent, error) {
	if a := s.agents[id]; a != nil {
		return a, nil
	}
	return nil, fmt.Errorf("not found")
}

type ciAskMessageService struct {
	interfaces.MessageService
	mu       sync.Mutex
	messages []*types.Message
}

func (s *ciAskMessageService) CreateMessage(_ context.Context, msg *types.Message) (*types.Message, error) {
	msg.ID = "ci-msg-" + msg.Role
	copy := *msg
	s.mu.Lock()
	s.messages = append(s.messages, &copy)
	s.mu.Unlock()
	return msg, nil
}
func (s *ciAskMessageService) UpdateMessage(_ context.Context, msg *types.Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messages = append(s.messages, msg)
	return nil
}

type ciAskSessionService struct {
	interfaces.SessionService
	mu             sync.Mutex
	agentCalls     int
	knowledgeCalls int
	hasDeadline    bool
	deadline       time.Time
}

func (s *ciAskSessionService) CreateSession(_ context.Context, session *types.Session) (*types.Session, error) {
	session.ID = "ci-ask-session"
	return session, nil
}
func (s *ciAskSessionService) SetSessionOwnerID(context.Context, uint64, string, string) error {
	return nil
}
func (s *ciAskSessionService) recordDeadline(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deadline, s.hasDeadline = ctx.Deadline()
}
func (s *ciAskSessionService) emitAnswer(ctx context.Context, bus *event.EventBus, agentMode bool) error {
	refs := []*types.SearchResult{{
		ID: "ci195-doc-000-chunk", KnowledgeID: "ci195-doc-000", KnowledgeBaseID: ci195KB,
		Content: "SYNTHETIC_195_ANSWER_REFERENCE",
	}}
	if err := bus.EmitAndWait(ctx, event.Event{Type: event.EventAgentReferences,
		Data: event.AgentReferencesData{References: refs}}); err != nil {
		return err
	}
	answer := "synthetic quick-answer reply"
	if agentMode {
		answer = "synthetic agent reply"
	}
	if err := bus.EmitAndWait(ctx, event.Event{Type: event.EventAgentFinalAnswer,
		Data: event.AgentFinalAnswerData{Content: answer, Done: true}}); err != nil {
		return err
	}
	if agentMode {
		return bus.EmitAndWait(ctx, event.Event{Type: event.EventAgentComplete,
			Data: event.AgentCompleteData{FinalAnswer: answer, KnowledgeRefs: []interface{}{refs[0]}}})
	}
	return nil
}
func (s *ciAskSessionService) KnowledgeQA(ctx context.Context, _ *types.QARequest, bus *event.EventBus) error {
	s.mu.Lock()
	s.knowledgeCalls++
	s.mu.Unlock()
	s.recordDeadline(ctx)
	return s.emitAnswer(ctx, bus, false)
}
func (s *ciAskSessionService) AgentQA(ctx context.Context, _ *types.QARequest, bus *event.EventBus) error {
	s.mu.Lock()
	s.agentCalls++
	s.mu.Unlock()
	s.recordDeadline(ctx)
	return s.emitAnswer(ctx, bus, true)
}

func TestRetrievalBudgetMCPCIWorkspaceAskRealAuth(t *testing.T) {
	d := ciNewPostgres(t)
	kbSvc := &ciAskKBService{kbs: map[string]*types.KnowledgeBase{
		ci195KB: {ID: ci195KB, TenantID: 99, Name: ci195KB, Type: types.KnowledgeBaseTypeDocument},
	}}
	tenants := service.NewTenantService(repository.NewTenantRepository(d.db), nil)

	for _, mode := range []struct {
		name      string
		agentMode string
		wantAgent int
		wantQuick int
		wantText  string
	}{
		{name: "agent", agentMode: types.AgentModeSmartReasoning, wantAgent: 1, wantQuick: 0, wantText: "synthetic agent reply"},
		{name: "quick-answer", agentMode: types.AgentModeQuickAnswer, wantAgent: 0, wantQuick: 1, wantText: "synthetic quick-answer reply"},
	} {
		t.Run(mode.name, func(t *testing.T) {
			agentID := "ci-agent-" + mode.name
			agent := &types.CustomAgent{
				ID: agentID, TenantID: 99, Name: "CI Ask Agent",
				Config: types.CustomAgentConfig{AgentMode: mode.agentMode, KBSelectionMode: "selected", KnowledgeBases: []string{ci195KB}},
			}
			sessions := &ciAskSessionService{}
			messages := &ciAskMessageService{}
			agents := &ciAskAgentService{agents: map[string]*types.CustomAgent{agentID: agent}}
			on := true
			cfg := &config.Config{Tenant: &config.TenantConfig{EnableRBAC: &on}}
			endpointRepo := repository.NewMCPEndpointRepository(d.db)
			endpointSvc := service.NewMCPEndpointService(endpointRepo, kbSvc, nil, agents)
			srv := mcpserver.NewServer(kbSvc, nil, nil, nil, sessions, messages, agents, nil, tenants, endpointRepo, d.db, cfg, nil, nil, nil, nil)

			token := fmt.Sprintf("mcp_ci_ask_%s_%d", mode.name, time.Now().UnixNano())
			ep, _, err := endpointSvc.Create(context.Background(), 99, &types.MCPEndpoint{
				TenantID: 99, Name: "ci-ask-" + mode.name, Enabled: true,
				KnowledgeBaseIDs:   types.StringArray{ci195KB},
				Tools:              types.StringArray{types.MCPEndpointToolAsk},
				DefaultAgentID:     agentID,
				RateLimitPerMinute: 60,
			})
			require.NoError(t, err)
			ep.TokenHash = service.HashMCPEndpointToken(token)
			require.NoError(t, endpointRepo.Update(context.Background(), ep))

			g := gin.New()
			RegisterMCPServerRoutes(g, srv, endpointSvc, tenants)
			httpSrv := httptest.NewServer(g)
			t.Cleanup(httpSrv.Close)
			c, err := client.NewStreamableHttpClient(httpSrv.URL+"/mcp/"+ep.ID,
				transport.WithHTTPHeaders(map[string]string{"Authorization": "Bearer " + token}))
			require.NoError(t, err)
			require.NoError(t, c.Start(context.Background()))
			t.Cleanup(func() { _ = c.Close() })
			_, err = c.Initialize(context.Background(), mcp.InitializeRequest{Params: mcp.InitializeParams{
				ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION, Capabilities: mcp.ClientCapabilities{},
				ClientInfo: mcp.Implementation{Name: "ci-workspace-ask-client", Version: "1"},
			}})
			require.NoError(t, err)
			listed, err := c.ListTools(context.Background(), mcp.ListToolsRequest{})
			require.NoError(t, err)
			require.Len(t, listed.Tools, 1)
			require.Equal(t, types.MCPEndpointToolAsk, listed.Tools[0].Name)

			result, err := c.CallTool(context.Background(), mcp.CallToolRequest{Params: mcp.CallToolParams{
				Name: types.MCPEndpointToolAsk, Arguments: map[string]any{"question": "Explain the procedure"},
			}})
			require.NoError(t, err)
			require.False(t, result.IsError, ciResultText(result))
			require.Contains(t, ciResultText(result), mode.wantText)
			require.Contains(t, ciResultText(result), "Sources:")
			sessions.mu.Lock()
			require.Equal(t, mode.wantAgent, sessions.agentCalls)
			require.Equal(t, mode.wantQuick, sessions.knowledgeCalls)
			require.True(t, sessions.hasDeadline, "ask deadline must be present")
			sessions.mu.Unlock()
		})
	}
}
