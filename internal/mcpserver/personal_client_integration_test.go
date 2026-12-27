package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// newGinMCPTestEngine mounts the workspace MCP Server on a gin engine with a
// middleware standing in for MCPEndpointAuth (the endpoint context is injected
// directly for this synthetic fixture).
func newGinMCPTestEngine(t *testing.T, srv *Server, ep *types.MCPEndpoint) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	inject := func(c *gin.Context) {
		ctx := context.WithValue(c.Request.Context(), types.MCPEndpointContextKey, ep)
		ctx = context.WithValue(ctx, types.TenantIDContextKey, ep.TenantID)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
	r.Handle("POST", "/mcp/:endpoint_id", inject, gin.WrapH(srv.Handler()))
	return r
}

// stubPersonalRetriever is a synthetic in-memory retrieval engine. It is not
// a production index or model: it lets a real MCP client exercise the actual
// Personal MCP HTTP transport, handler guard and PortalMCPKnowledge mapping
// over synthetic fixture rows.
type stubPersonalRetriever struct {
	rows func(params types.RetrieveParams) ([]*types.RetrieveResult, error)
}

func (stubPersonalRetriever) EngineType() types.RetrieverEngineType {
	return types.PostgresRetrieverEngineType
}

func (r stubPersonalRetriever) Retrieve(ctx context.Context,
	params types.RetrieveParams) ([]*types.RetrieveResult,
	error,
) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.rows == nil {
		return nil, nil
	}
	return r.rows(params)
}

// newPersonalClientServer builds a Personal MCP server over the synthetic
// documentaccess fixture, exposing the real handler and a real streamable HTTP
// transport.
func newPersonalClientServer(t *testing.T) (*PersonalServer, *fixture.Fixture) {
	t.Helper()
	f := fixture.New(t)
	portal := f.Portal(t)
	knowledge := &service.PortalMCPKnowledge{
		Resolver:  portal,
		Knowledge: repository.NewKnowledgeRepository(f.DB),
		Chunks:    repository.NewChunkRepository(f.DB),
		Wiki:      &repository.PersonalWikiStore{DB: f.DB},
	}
	knowledge.Engine = func(_ context.Context, _ access.PortalKBDescriptor) (access.DocumentRetriever, error) {
		return stubPersonalRetriever{rows: func(params types.RetrieveParams) ([]*types.RetrieveResult, error) {
			var chunks []*types.Chunk
			if err := f.DB.Where("knowledge_base_id IN ? AND is_enabled = true",
				params.KnowledgeBaseIDs).Find(&chunks).Error; err != nil {
				return nil, err
			}
			result := &types.RetrieveResult{
				RetrieverType:       params.RetrieverType,
				RetrieverEngineType: types.PostgresRetrieverEngineType,
			}
			for _, chunk := range chunks {
				if len(params.KnowledgeBaseIDs) > 0 && !containsString(params.KnowledgeBaseIDs, chunk.KnowledgeBaseID) {
					continue
				}
				result.Results = append(result.Results, &types.IndexWithScore{
					ID: chunk.ID, ChunkID: chunk.ID, KnowledgeID: chunk.KnowledgeID,
					KnowledgeBaseID: chunk.KnowledgeBaseID, Content: chunk.Content,
					SourceType: types.ChunkSourceType, Score: 0.9,
				})
			}
			return []*types.RetrieveResult{result}, nil
		}}, nil
	}
	knowledge.Embed = func(context.Context, access.PortalKBDescriptor, string) ([]float32, error) {
		return []float32{1, 0, 0}, nil
	}
	knowledge.SearchCapabilities = func(context.Context, access.PortalKBDescriptor) ([]string, error) {
		return []string{"keyword", "semantic", "hybrid"}, nil
	}
	return NewPersonalServer(true, knowledge), f
}

func containsString(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

// newRealPersonalClient serves the Personal MCP HTTP handler on a loopback
// httptest server and returns a real mcp-go Streamable HTTP client already
// initialized via the MCP protocol.
func newRealPersonalClient(t *testing.T, s *PersonalServer, token string) (*client.Client, string) {
	t.Helper()
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The real router's PersonalMCPAuth resolves the bearer token and
		// installs the authenticated user/principal. Here the synthetic test
		// key is presented as a bearer credential carrying the fixture key.
		r = r.WithContext(fixture.Key("A", 1, 1, true))
		s.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(httpServer.Close)
	c, err := client.NewStreamableHttpClient(
		httpServer.URL+personalPath,
		transport.WithHTTPHeaders(map[string]string{
			"Authorization": "Bearer " + token,
			"X-Tenant-ID":   "1",
		}),
	)
	require.NoError(t, err)
	require.NoError(t, c.Start(context.Background()))
	_, err = c.Initialize(context.Background(), mcp.InitializeRequest{
		Params: mcp.InitializeParams{
			ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
			Capabilities:    mcp.ClientCapabilities{},
			ClientInfo:      mcp.Implementation{Name: "knowhub-real-client-test", Version: "1.0.0"},
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c, httpServer.URL
}

func TestPersonalMCPRealClientInitializeListSearchListRead(t *testing.T) {
	s, f := newPersonalClientServer(t)
	require.NotNil(t, f)
	c, _ := newRealPersonalClient(t, s, "synthetic-test-key")

	listed, err := c.ListTools(context.Background(), mcp.ListToolsRequest{})
	require.NoError(t, err)
	names := make([]string, 0, len(listed.Tools))
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	require.Contains(t, names, "search_knowledge")
	require.Contains(t, names, "list_documents")
	require.Contains(t, names, "read_document")
	require.NotContains(t, names, "ask")

	// 1. search_knowledge over the real MCP HTTP transport.
	search, err := c.CallTool(context.Background(), mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "search_knowledge", Arguments: map[string]any{
			"query": "PUBLIC", "knowledge_base_ids": []string{"public-kb"},
		}},
	})
	require.NoError(t, err)
	require.False(t, search.IsError, resultText(t, search))
	var searchPayload struct {
		Status  string `json:"status"`
		Results []struct {
			DocumentID string `json:"knowledge_id"`
			Text       string `json:"content"`
			KBID       string `json:"knowledge_base_id"`
		} `json:"results"`
	}
	require.NoError(t, json.Unmarshal([]byte(resultText(t, search)), &searchPayload))
	require.Contains(t, []string{"complete", "partial"}, searchPayload.Status)
	for _, hit := range searchPayload.Results {
		require.Equal(t, "public-kb", hit.KBID)
		require.NotContains(t, hit.Text, fixture.Canary, "denied content must never appear in a search hit")
	}
	require.Contains(t, resultText(t, search), fixture.PublicText)

	// 2. list_documents over the real MCP HTTP transport.
	list, err := c.CallTool(context.Background(), mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "list_documents", Arguments: map[string]any{
			"knowledge_base_id": "public-kb",
		}},
	})
	require.NoError(t, err)
	require.False(t, list.IsError, resultText(t, list))
	var listedDocs struct {
		Total     int `json:"total"`
		Documents []struct {
			KnowledgeID string `json:"knowledge_id"`
		} `json:"documents"`
	}
	require.NoError(t, json.Unmarshal([]byte(resultText(t, list)), &listedDocs))
	require.NotEmpty(t, listedDocs.Documents)
	docID := listedDocs.Documents[0].KnowledgeID
	require.Contains(t, docID, "public-doc")
	require.NotContains(t, resultText(t, list), "denied-doc")

	// 3. read_document over the real MCP HTTP transport.
	read, err := c.CallTool(context.Background(), mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "read_document", Arguments: map[string]any{
			"knowledge_id": docID,
		}},
	})
	require.NoError(t, err)
	require.False(t, read.IsError, resultText(t, read))
	require.Contains(t, resultText(t, read), fixture.PublicText)
	require.NotContains(t, resultText(t, read), fixture.Canary)

	// The seeded canary/denied document must not be reachable through the
	// Personal surface even when named directly.
	denied, err := c.CallTool(context.Background(), mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "read_document", Arguments: map[string]any{
			"knowledge_id": "denied-doc",
		}},
	})
	if err != nil {
		// MCP tool errors may surface as a protocol error or as an isError result.
		require.Contains(t, strings.ToLower(err.Error()), "denied")
	} else {
		require.True(t, denied.IsError || !strings.Contains(resultText(t, denied), fixture.Canary),
			"denied source content must not leak through the real transport")
	}
}

func resultText(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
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

// blockingPersonalRetriever blocks on its request context once started.
type blockingPersonalRetriever struct {
	trace   *deadlineObservation
	started chan struct{}
	errs    chan error
	once    sync.Once
}

func (r *blockingPersonalRetriever) EngineType() types.RetrieverEngineType {
	return types.PostgresRetrieverEngineType
}

func (r *blockingPersonalRetriever) Retrieve(ctx context.Context,
	_ types.RetrieveParams) ([]*types.RetrieveResult,
	error,
) {
	r.once.Do(func() {
		r.trace.mark(&r.trace.retrieval)
		close(r.started)
	})
	<-ctx.Done()
	r.trace.observeDone(ctx, &r.trace.retrievalDone)
	select {
	case r.errs <- ctx.Err():
	default:
	}
	return nil, ctx.Err()
}

// TestPersonalMCPRealClientRequestDeadlineIsBounded drives a real mcp-go
// Streamable HTTP client against the real Personal MCP handler with a
// controllable blocking retriever. It asserts the request entered the
// server-side retrieval path (the started barrier), the client received a
// non-empty deadline/cancel error (not a discarded result), the elapsed time
// is bounded, the server request context was canceled, and admission is
// released back to zero.
func TestPersonalMCPRealClientRequestDeadlineIsBounded(t *testing.T) {
	f := fixture.New(t)
	portal := f.Portal(t)
	trace := &deadlineObservation{origin: time.Now()}
	defer func() { t.Log(trace.summary()) }()
	started := make(chan struct{})
	serverCtxErr := make(chan error, 1)
	retriever := &blockingPersonalRetriever{trace: trace, started: started, errs: serverCtxErr}
	knowledge := &service.PortalMCPKnowledge{
		Resolver:  portal,
		Knowledge: repository.NewKnowledgeRepository(f.DB),
		Chunks:    repository.NewChunkRepository(f.DB),
		Wiki:      &repository.PersonalWikiStore{DB: f.DB},
	}
	knowledge.Engine = func(context.Context, access.PortalKBDescriptor) (access.DocumentRetriever, error) {
		return retriever, nil
	}
	knowledge.Embed = func(context.Context, access.PortalKBDescriptor, string) ([]float32, error) {
		return []float32{1, 0, 0}, nil
	}
	knowledge.SearchCapabilities = func(context.Context, access.PortalKBDescriptor) ([]string, error) {
		return []string{"keyword", "semantic", "hybrid"}, nil
	}
	s := NewPersonalServer(true, knowledge)
	s.handler = trace.afterHTTPAuthorization(s.handler)
	httpServer := httptest.NewServer(trace.atRequest(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Keep the net/http request context so a client disconnect/deadline
		// actually cancels the server-side request, while adding the fixture
		// synthetic principal directly in place of PersonalMCPAuth.
		ctx := types.WithCaller(r.Context(), types.Caller{
			TenantID: 1, UserID: "A", Role: types.TenantRoleViewer,
		})
		ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: "A"})
		ctx = types.WithExecutionTenant(ctx, 1)
		ctx = types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{
			KeyID: 1, ScopeType: types.APIKeyScopeUserMCP,
			Capabilities: types.StringArray{"retrieve", "enterprise_retrieve"},
		})
		s.Handler().ServeHTTP(w, r.WithContext(ctx))
	})))
	defer httpServer.Close()
	c, err := client.NewStreamableHttpClient(
		httpServer.URL+personalPath, transport.WithHTTPHeaderFunc(deadlineCallHeaders),
	)
	if err != nil {
		t.Fatal("client construction failed")
	}
	if c.Start(context.Background()) != nil {
		t.Fatal("client start failed")
	}
	defer func() {
		if c.Close() != nil {
			t.Error("client close failed")
		}
	}()
	_, err = c.Initialize(context.Background(), mcp.InitializeRequest{
		Params: mcp.InitializeParams{
			ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
			Capabilities:    mcp.ClientCapabilities{},
			ClientInfo:      mcp.Implementation{Name: "deadline-client", Version: "1"},
		},
	})
	if err != nil {
		t.Fatal("client initialization failed")
	}

	// A short client budget forces the real Streamable HTTP client to abort
	// while the server-side retrieval is still blocked. The started barrier
	// proves the request actually entered the server retrieval path.
	marked := context.WithValue(context.Background(), deadlineCallKey{}, true)
	ctx, cancel := context.WithTimeout(marked, 120*time.Millisecond)
	defer cancel()
	begin := time.Now()
	trace.mark(&trace.call)
	_, callErr := c.CallTool(ctx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "search_knowledge", Arguments: map[string]any{
			"query":              "PUBLIC",
			"knowledge_base_ids": []string{"public-kb"},
		}},
	})
	elapsed := time.Since(begin)
	trace.mark(&trace.returned)
	trace.observeDone(ctx, &trace.clientDone)
	if callErr == nil || callErr.Error() == "" {
		t.Fatal("missing client deadline error")
	}
	require.True(t, errors.Is(callErr, context.DeadlineExceeded) || errors.Is(callErr, context.Canceled) ||
		strings.Contains(strings.ToLower(callErr.Error()), "deadline") ||
		strings.Contains(strings.ToLower(callErr.Error()), "timeout") ||
		strings.Contains(strings.ToLower(callErr.Error()), "context"),
		"unexpected client error class")
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("retrieval start not observed at barrier")
	}
	select {
	case err := <-serverCtxErr:
		require.Error(t, err, "the server request context must be canceled")
	case <-time.After(2 * time.Second):
		t.Fatal("server retrieval context was not canceled after the client deadline")
	}
	require.GreaterOrEqual(t, elapsed, 40*time.Millisecond,
		"the client must actually wait for the deadline, not fail immediately")
	require.Less(t, elapsed, 2*time.Second,
		"the client deadline must bound the call far below the server timeout")
	require.Eventually(t, func() bool {
		return s.admission.snapshot("A").Active == 0
	}, 2*time.Second, 10*time.Millisecond, "admission slot must be released to zero")
}

// workspaceAskClientFixture wires a workspace MCP Server whose ask tool runs
// the real sessionService.AgentQA/KnowledgeQA dispatch path is outside this
// package; here the ask handler is exercised through the real MCP HTTP
// transport and the real handleAsk->runQA dispatch, with a synthetic session
// service that records which QA branch ran.
func TestWorkspaceMCPRealClientInitializeListAsk(t *testing.T) {
	for _, mode := range []struct {
		name      string
		agentMode string
		kind      string
	}{
		{name: "quick-answer", agentMode: types.AgentModeQuickAnswer, kind: "quick"},
		{name: "agent", agentMode: types.AgentModeSmartReasoning, kind: "agent"},
	} {
		t.Run(mode.name, func(t *testing.T) {
			dispatchSessions := &askDispatchSessionService{}
			messages := &recordingAskMessageService{}
			agent := &types.CustomAgent{
				ID: "agent-1", TenantID: 1,
				Config: types.CustomAgentConfig{
					AgentMode:       mode.agentMode,
					KBSelectionMode: "selected",
					KnowledgeBases:  []string{"kb-1"},
				},
			}
			kbs := &stubKBService{kbs: map[string]*types.KnowledgeBase{"kb-1": {ID: "kb-1", TenantID: 1}}}
			agents := &stubAgentService{agents: map[string]*types.CustomAgent{agent.ID: agent}}
			srv := NewServer(kbs,
				nil,
				nil,
				nil,
				dispatchSessions,
				messages,
				agents,
				nil,
				nil,
				nil,
				nil,
				nil,
				nil,
				nil,
				nil,
				nil)
			sessions := dispatchSessions
			ep := askEndpoint("agent-1")
			ginEngine := newGinMCPTestEngine(t, srv, ep)
			httpServer := httptest.NewServer(ginEngine)
			defer httpServer.Close()

			c, err := client.NewStreamableHttpClient(httpServer.URL+"/mcp/ep-1",
				transport.WithHTTPHeaders(map[string]string{"Authorization": "Bearer synthetic-endpoint-token"}))
			require.NoError(t, err)
			require.NoError(t, c.Start(context.Background()))
			defer func() { require.NoError(t, c.Close()) }()
			init, err := c.Initialize(context.Background(), mcp.InitializeRequest{
				Params: mcp.InitializeParams{
					ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
					Capabilities:    mcp.ClientCapabilities{},
					ClientInfo:      mcp.Implementation{Name: "workspace-real-client-test", Version: "1.0.0"},
				},
			})
			require.NoError(t, err)
			require.NotEmpty(t, init.ServerInfo.Name)

			listed, err := c.ListTools(context.Background(), mcp.ListToolsRequest{})
			require.NoError(t, err)
			var names []string
			for _, tool := range listed.Tools {
				names = append(names, tool.Name)
			}
			require.Equal(t, []string{"ask"}, names, "only the endpoint allowlisted tool is exposed")

			result, err := c.CallTool(context.Background(), mcp.CallToolRequest{
				Params: mcp.CallToolParams{Name: "ask", Arguments: map[string]any{
					"question": "Explain the procedure",
				}},
			})
			require.NoError(t, err)
			require.False(t, result.IsError, resultText(t, result))
			require.Equal(t, 1, sessions.knowledgeCalls+sessions.agentCalls, "exactly one QA branch ran")
			if mode.kind == "agent" {
				require.Equal(t, 1, sessions.agentCalls)
				require.Zero(t, sessions.knowledgeCalls)
			} else {
				require.Equal(t, 1, sessions.knowledgeCalls)
				require.Zero(t, sessions.agentCalls)
			}
			require.True(t, sessions.hasDeadline, "ask preserves its bounded QA timeout")
			require.Contains(t, resultText(t, result), "Sources:")
		})
	}
}
