package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func TestPersonalContentUsesSeparateRegistryAndAdmissionSlots(t *testing.T) {
	s := ConfigurePersonalContentServer(
		NewPersonalServer(true, &service.PortalMCPKnowledge{}),
		&service.PersonalContent{},
	)
	ctx := types.WithTenantAPIKeyScope(
		types.WithPrincipal(context.Background(), types.Principal{Type: types.PrincipalWebUser, ID: "owner"}),
		types.TenantAPIKeyScope{
			ScopeType:    types.APIKeyScopeUserMCP,
			Capabilities: types.StringArray{"retrieve", "add_content"},
		},
	)
	schemas := map[bool]map[string]mcp.Tool{}
	list := func(isolated bool, capable bool) []string {
		r := httptest.NewRequest(
			"POST",
			personalPath,
			bytes.NewBufferString(
				`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`),
		)
		if capable {
			r = r.WithContext(ctx)
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		w := httptest.NewRecorder()
		if isolated {
			s.handler.ServeHTTP(w, r)
		} else {
			s.externalHandler.ServeHTTP(w, r)
		}
		require.Equal(t, 200, w.Code)
		var result struct {
			Result struct {
				Tools []mcp.Tool `json:"tools"`
			} `json:"result"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		schemas[isolated] = map[string]mcp.Tool{}
		names := []string{}
		for _, tool := range result.Result.Tools {
			names = append(names, tool.Name)
			schemas[isolated][tool.Name] = tool
		}
		return names
	}
	require.Len(t, list(true, true), 10)
	require.NotContains(t, list(true, true), "add_document")
	require.Len(t, list(false, false), 10)
	// add_content advertises the three content tools; delete_content only
	// advertises delete_document and never implies content creation.
	addOnly := types.WithTenantAPIKeyScope(
		types.WithPrincipal(context.Background(), types.Principal{Type: types.PrincipalWebUser, ID: "owner"}),
		types.TenantAPIKeyScope{ScopeType: types.APIKeyScopeUserMCP, Capabilities: types.StringArray{"retrieve", "add_content"}},
	)
	deleteOnly := types.WithTenantAPIKeyScope(
		types.WithPrincipal(context.Background(), types.Principal{Type: types.PrincipalWebUser, ID: "owner"}),
		types.TenantAPIKeyScope{ScopeType: types.APIKeyScopeUserMCP, Capabilities: types.StringArray{"retrieve", "delete_content"}},
	)
	toolsFor := func(ctx context.Context) []string {
		r := httptest.NewRequest("POST", personalPath,
			bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)).WithContext(ctx)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		w := httptest.NewRecorder()
		s.externalHandler.ServeHTTP(w, r)
		require.Equal(t, 200, w.Code)
		var result struct {
			Result struct {
				Tools []mcp.Tool `json:"tools"`
			} `json:"result"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		names := []string{}
		for _, tool := range result.Result.Tools {
			names = append(names, tool.Name)
		}
		return names
	}
	require.ElementsMatch(t, []string{
		"list_knowledge_bases", "search_knowledge", "grep_chunks", "list_documents",
		"read_document", "wiki_search", "wiki_read_page", "wiki_index",
		"search_documents", "get_knowledge_base",
		"list_writable_knowledge_bases", "add_document", "upload_document", "get_document_processing_status",
	}, toolsFor(addOnly))
	require.ElementsMatch(t, []string{
		"list_knowledge_bases", "search_knowledge", "grep_chunks", "list_documents",
		"read_document", "wiki_search", "wiki_read_page", "wiki_index",
		"search_documents", "get_knowledge_base",
		"delete_document",
	}, toolsFor(deleteOnly))
	require.Len(t, list(false, true), 14)
	// Old keys and add_content-only keys never see delete_document.
	require.NotContains(t, toolsFor(addOnly), "delete_document")
	for name, tool := range schemas[true] {
		require.Equal(t, tool, schemas[false][name], "shared read schema: %s", name)
	}
	for i := 0; i < s.admission.global; i++ {
		release, err := s.admission.acquire(ctx, "busy-"+strconv.Itoa(i))
		require.NoError(t, err)
		defer release()
	}
	// Write admission is independent even when every query slot is occupied.
	r := httptest.NewRequest("POST", personalPath, bytes.NewBufferString(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"add_docume`+
			`nt","arguments":{"knowledge_base_id":"kb","title":"t","content":"body","id`+
			`empotency_key":"request-1"}}}`)).
		WithContext(ctx)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	require.Equal(t, 200, w.Code)
	require.Contains(t, w.Body.String(), "choose a current writable")
	require.Equal(t, s.admission.global, s.admission.snapshot("owner").Active)
}

func TestPersonalDeleteContentRequiresExplicitCapabilityAndSeparatesAdd(t *testing.T) {
	s := ConfigurePersonalContentServer(
		NewPersonalServer(true, &service.PortalMCPKnowledge{}),
		&service.PersonalContent{},
	)
	s.content = contentFixture{status: "completed"}
	call := func(capabilities []string, name string, args map[string]any) (bool, string) {
		ctx := types.WithPrincipal(context.Background(), types.Principal{Type: types.PrincipalWebUser, ID: "owner"})
		ctx = types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{
			ScopeType:    types.APIKeyScopeUserMCP,
			Capabilities: types.StringArray(capabilities),
		})
		body, e := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": name, "arguments": args},
		})
		require.NoError(t, e)
		r := httptest.NewRequest("POST", personalPath, bytes.NewReader(body)).WithContext(ctx)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		require.Equal(t, 200, w.Code)
		return w.Body.String() != "", w.Body.String()
	}
	// add_content-only cannot invoke delete_document directly, nor see it.
	_, body := call([]string{"retrieve", "add_content"}, "delete_document", map[string]any{
		"knowledge_id": "doc", "operation_id": "delete-1",
	})
	require.Contains(t, body, "isError")
	require.Contains(t, body, "delete_content capability required")
	// delete_content-only can delete but cannot add or upload content.
	_, body = call([]string{"retrieve", "delete_content"}, "delete_document", map[string]any{
		"knowledge_id": "doc", "operation_id": "delete-1",
	})
	require.NotContains(t, body, "isError")
	require.Contains(t, body, `"state":"trashed"`)
	require.NotContains(t, body, "synthetic")
	_, body = call([]string{"retrieve", "delete_content"}, "add_document", map[string]any{
		"knowledge_base_id": "kb", "title": "t", "content": "b", "idempotency_key": "k-12345678",
	})
	require.Contains(t, body, "isError")
	require.Contains(t, body, "add_content capability required")
	_, body = call([]string{"retrieve", "delete_content"}, "upload_document", map[string]any{
		"knowledge_base_id": "kb", "filename": "x.txt", "content_base64": "Ym9keQ==", "idempotency_key": "k-12345678",
	})
	require.Contains(t, body, "isError")
	require.Contains(t, body, "add_content capability required")
	// delete_document validates its strict argument set.
	_, body = call([]string{"retrieve", "delete_content"}, "delete_document", map[string]any{
		"knowledge_id": "doc", "operation_id": "delete-1", "batch": []string{"doc"},
	})
	require.Contains(t, body, "isError")
	require.Contains(t, body, "unexpected delete arguments")
}

func TestIsolatedPersonalRejectsAllWriteNamesAndHeaderClaims(t *testing.T) {
	s := ConfigurePersonalContentServer(
		NewPersonalServer(true, &service.PortalMCPKnowledge{}),
		&service.PersonalContent{},
	)
	for _, name := range []string{
		"add_document", "upload_document", "get_document_processing_status", "list_writable_knowledge_bases",
		"update_document", "delete_document", "ingest",
	} {
		body, _ := json.Marshal(
			map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"method":  "tools/call",
				"params":  map[string]any{"name": name, "arguments": map[string]any{"knowledge_base_id": "kb"}},
			},
		)
		r := httptest.NewRequest("POST", isolatedPersonalPath, bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Environment", "external")
		r.Header.Set("X-Isolated", "false")
		r.Header.Set("X-Tenant-ID", "999")
		r = r.WithContext(
			types.WithTenantAPIKeyScope(
				r.Context(),
				types.TenantAPIKeyScope{
					ScopeType:    types.APIKeyScopeUserMCP,
					Capabilities: types.StringArray{"retrieve", "add_content"},
				},
			),
		)
		w := httptest.NewRecorder()
		s.IsolatedHandler().ServeHTTP(w, r)
		require.Equal(t, 400, w.Code, name)
	}
}
