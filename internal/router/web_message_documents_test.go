package router

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type webDocumentMessages struct {
	interfaces.MessageService
	message *types.Message
}

func (s webDocumentMessages) GetMessage(_ context.Context, session, message string) (*types.Message, error) {
	if session != s.message.SessionID || message != s.message.ID {
		return nil, access.ErrNotFound
	}
	return s.message, nil
}

type webDocumentKnowledge struct {
	*webSourceKnowledge
	opened int
	caller types.Caller
	owner  uint64
}

func (k *webDocumentKnowledge) GetKnowledgeFile(ctx context.Context, _ string) (io.ReadCloser, string, error) {
	k.opened++
	k.caller = types.CallerFromContext(ctx)
	k.owner = types.MustTenantIDFromContext(ctx)
	return io.NopCloser(strings.NewReader("Controlled original document B")), "controlled.txt", nil
}

type webDocumentChunks struct {
	interfaces.ChunkService
	row *types.Chunk
}

func (k webDocumentChunks) GetChunkByIDOnly(_ context.Context, id string) (*types.Chunk, error) {
	if k.row.ID != id {
		return nil, access.ErrNotFound
	}
	return k.row, nil
}

func TestWebMessageDocumentRoutesUseEvidenceAndActualReadRoles(t *testing.T) {
	gin.SetMode(gin.TestMode)
	users := webSourceUsers{user: &types.User{ID: "user-a", IsActive: true}}
	members := webSourceMembers{members: []*types.TenantMember{
		{UserID: "user-a", TenantID: 1, Role: types.TenantRoleAdmin, Status: types.TenantMemberStatusActive},
		{UserID: "user-a", TenantID: 2, Role: types.TenantRoleViewer, Status: types.TenantMemberStatusActive},
	}}
	tenants := &webSourceTenantResolver{tenants: map[uint64]*types.Tenant{
		1: {ID: 1, Status: "active"}, 2: {ID: 2, Status: "active"},
	}}
	resolver := access.NewWebWorkspaceAccessResolver(users, members, tenants)
	documents := &webDocumentKnowledge{webSourceKnowledge: &webSourceKnowledge{rows: map[string]*types.Knowledge{
		"doc-b": {
			ID: "doc-b", KnowledgeBaseID: "kb-b", TenantID: 2, Title: "Controlled B",
			FileName: "controlled.txt", FilePath: "local://2/private-source.txt", FileType: "txt",
			EnableStatus: "enabled", UpdatedAt: webSourceDocUpdated,
		},
	}}}
	chunk := &types.Chunk{
		ID: "chunk-b", KnowledgeID: "doc-b", KnowledgeBaseID: "kb-b", TenantID: 2,
		IsEnabled: true, Content: "Controlled B quotation", ChunkType: "text",
	}
	params := RouterParams{
		MessageService:   webDocumentMessages{message: webSourceMessage()},
		KnowledgeService: documents, WebWorkspaceAccessResolver: resolver,
		KBService:    webSourceKBService{kbs: webSourceKBs{"kb-b": {ID: "kb-b", TenantID: 2}}},
		ChunkService: webDocumentChunks{row: chunk},
	}
	ctx := webSourceContext("user-a", 1)
	engine := gin.New()
	engine.Use(func(c *gin.Context) { c.Request = c.Request.WithContext(ctx) })
	registerWebMessageDocumentRoutes(engine.Group("/api/v1"), params, &rbacGuards{})
	request := func(path string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet,
			"/api/v1/sessions/session-1/messages/message-1/knowledge/"+path, nil))
		return response
	}
	metadata := request("doc-b")
	require.Equal(t, http.StatusOK, metadata.Code)
	require.Contains(t, metadata.Body.String(), "Controlled B")
	require.NotContains(t, metadata.Body.String(), "local://")
	require.Equal(t, "private, no-store", metadata.Header().Get("Cache-Control"))
	require.Equal(t, http.StatusOK, request("doc-b/chunks/chunk-b").Code)
	require.Equal(t, http.StatusForbidden, request("doc-d").Code)
	chunk.KnowledgeID = "doc-d"
	require.Equal(t, http.StatusNotFound, request("doc-b/chunks/chunk-b").Code)
	chunk.KnowledgeID = "doc-b"
	chunk.IsEnabled = false
	require.Equal(t, http.StatusNotFound, request("doc-b/chunks/chunk-b").Code)
	chunk.IsEnabled = true
	preview := request("doc-b/preview")
	require.Equal(t, "Controlled original document B", preview.Body.String())
	require.Equal(t, uint64(2), documents.owner)
	require.Equal(t, types.CallerFromContext(ctx), documents.caller, "retrieval never changes Caller")
	require.Equal(t, http.StatusForbidden, request("doc-b/download").Code,
		"admin in A must not become editor in B")
	members.members[1].Role = types.TenantRoleContributor
	require.Equal(t, http.StatusOK, request("doc-b/download").Code)
	members.members[1].Status = types.TenantMemberStatusSuspended
	opened := documents.opened
	require.Equal(t, http.StatusForbidden, request("doc-b/preview").Code)
	require.Equal(t, opened, documents.opened, "revocation is checked before opening storage")
}
