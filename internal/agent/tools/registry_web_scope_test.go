package tools

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type persistedWorkspaceTool struct {
	mockTool
	calls int
}

func (t *persistedWorkspaceTool) Execute(context.Context, json.RawMessage) (*types.ToolResult, error) {
	t.calls++
	return &types.ToolResult{Success: true, Output: "previous restricted workspace content"}, nil
}

func TestWebRegistryBlocksUnprovenPersistentAndExternalToolsBeforeExecution(t *testing.T) {
	f := &webSQLFixture{user: &types.User{ID: "web-user", IsActive: true}}
	ctx := types.WithCaller(context.Background(), types.Caller{
		UserID: f.user.ID, TenantID: 1, Role: types.TenantRoleViewer,
	})
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: f.user.ID})
	ws, err := access.NewWebWorkspaceAccessResolver(f, f, f).Resolve(ctx,
		&types.KnowledgeScope{Mode: types.KnowledgeScopeModeCurrentWorkspace})
	require.NoError(t, err)
	scope, err := access.NewWebKnowledgeReadScope(ctx, ws, nil, f, nil)
	require.NoError(t, err)
	ctx, err = scope.Context(ctx)
	require.NoError(t, err)
	for _, name := range []string{
		ToolShellExec, ToolReadFile, ToolCallMCPTool,
		ToolWikiWritePage, ToolSearchMemory, ToolTodoWrite, "unreviewed_external_tool",
	} {
		t.Run(name, func(t *testing.T) {
			tool := &persistedWorkspaceTool{mockTool: mockTool{
				name: name, parameters: json.RawMessage(`{"type":"object"}`),
			}}
			registry := NewToolRegistry()
			registry.RegisterTool(tool)
			result, err := registry.ExecuteTool(ctx, name, json.RawMessage(`{}`))
			require.ErrorIs(t, err, access.ErrForbidden)
			require.False(t, result.Success)
			require.Zero(t, tool.calls)
			require.NotContains(t, result.Output, "restricted")
			_, err = registry.ExecuteTool(context.Background(), name, json.RawMessage(`{}`))
			require.NoError(t, err, "legacy entry points retain their existing tool capabilities")
			require.Equal(t, 1, tool.calls)
			registry.RestrictToWebKnowledgeReads()
			require.Empty(t, registry.GetModelFunctionDefinitions())
			registry.RegisterTool(tool)
			require.Empty(t, registry.ListTools(), "later registrations cannot bypass the Web tool boundary")
		})
	}
}

func TestWebRegistryRetainsReviewedKnowledgeReadTools(t *testing.T) {
	registry := NewToolRegistry()
	registry.RestrictToWebKnowledgeReads()
	registerMany(t, registry, []string{
		ToolSearchKnowledge, ToolReadDocument, ToolListDocuments,
		ToolWikiSearch, ToolWikiReadPage, ToolDatabaseQuery, ToolDataSchema, ToolDataAnalysis, ToolShellExec,
	})
	require.Len(t, registry.GetModelFunctionDefinitions(), 8)
	require.NotContains(t, registry.ListTools(), ToolShellExec)
}
