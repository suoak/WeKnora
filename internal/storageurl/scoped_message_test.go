package storageurl

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestScopedMessageHistoryNeverMintsPublicResourceURLs(t *testing.T) {
	const body = "![source](resource://xifDo7NTSL300Lp1goVutw)"
	message := &types.Message{Content: body, ExecutionContext: types.MessageExecutionContext{
		KnowledgeScope: &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces},
	}}
	w := publicRewriter("https://cdn.example.com/permanent-source.png")
	out := w.RewriteMessagesResponse(context.Background(), []*types.Message{message})
	require.Equal(t, body, out[0].Content)
	require.True(t, out[0].KnowledgeScopeBound)
	require.Equal(t, body, message.Content)
	legacy := &types.Message{Content: body}
	w.RewriteMessages(context.Background(), []*types.Message{legacy})
	require.Contains(t, legacy.Content, "https://cdn.example.com/permanent-source.png")
	w.RewriteMessages(context.Background(), []*types.Message{message})
	require.Equal(t, body, message.Content)
}

func TestScopedUserUploadsKeepAuthenticatedHandlesWithoutAssistantScope(t *testing.T) {
	const handle = "resource://xifDo7NTSL300Lp1goVutw"
	message := &types.Message{
		Role: "user", Content: "![upload](" + handle + ")",
		Images: types.MessageImages{{URL: handle}}, ExecutionContext: types.MessageExecutionContext{
			AuthenticatedResources: true,
		},
	}
	w := publicRewriter("https://cdn.example.com/permanent-upload.png")
	out := w.RewriteMessagesResponse(context.Background(), []*types.Message{message})
	require.Equal(t, message.Content, out[0].Content)
	require.Equal(t, handle, out[0].Images[0].URL)
	require.True(t, out[0].AuthenticatedResources)
	require.False(t, out[0].KnowledgeScopeBound)
	require.Nil(t, message.ExecutionContext.KnowledgeScope)
	w.RewriteMessages(context.Background(), []*types.Message{message})
	require.Equal(t, handle, message.Images[0].URL)
	legacy := &types.Message{Role: "user", Images: types.MessageImages{{URL: handle}}}
	w.RewriteMessages(context.Background(), []*types.Message{legacy})
	require.Contains(t, legacy.Images[0].URL, "https://cdn.example.com/permanent-upload.png")
}
