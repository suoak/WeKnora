package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type scopedSuggestionMessageService struct {
	interfaces.MessageService
	message *types.Message
}

func (s scopedSuggestionMessageService) GetMessage(context.Context, string, string) (*types.Message, error) {
	return s.message, nil
}

func TestScopedSuggestionsStopBeforeCacheOrModelAccess(t *testing.T) {
	service := &messageSuggestionService{messageService: scopedSuggestionMessageService{
		message: &types.Message{Role: "assistant", IsCompleted: true, ExecutionContext: types.MessageExecutionContext{
			KnowledgeScope: &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces},
		}},
	}}
	_, err := service.EnsureFollowUps(context.Background(), "session", "answer", false)
	require.ErrorIs(t, err, access.ErrForbidden)
	_, err = service.GetFollowUps(context.Background(), "session", "answer")
	require.ErrorIs(t, err, access.ErrForbidden)
}

func TestScopedMessageBodiesRevalidateFullEvidenceAndPreservePagination(t *testing.T) {
	ctx, session, req, kbs, user := webQAFixture(t, &types.KnowledgeScope{
		Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
	})
	scoped, err := session.prepareWebKnowledgeQA(ctx, req)
	require.NoError(t, err)
	scope, _, err := access.WebKnowledgeReadScopeFromContext(scoped)
	require.NoError(t, err)
	document, err := session.knowledgeService.GetKnowledgeByIDOnly(scoped, "a-allowed")
	require.NoError(t, err)
	require.NoError(t, scope.CheckDocument(scoped, document))
	evidence, err := scope.EvidenceSnapshot(scoped)
	require.NoError(t, err)
	service := &messageService{
		kbService: kbs, knowService: session.knowledgeService,
		webWorkspaces: access.NewWebWorkspaceAccessResolver(webQAUser{user: user}, webQAMembers{}, webQATenants{}),
	}
	answer := &types.Message{
		ID: "answer", SessionID: "session", RequestID: "turn", Role: "assistant",
		Content: "Controlled source answer", IsCompleted: true,
		AgentSteps: types.AgentSteps{{}}, ExecutionContext: types.MessageExecutionContext{
			KnowledgeScope:    &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces},
			KnowledgeEvidence: evidence, KnowledgeEvidenceVerified: true,
		},
	}
	legacy := &types.Message{ID: "legacy", Role: "assistant", Content: "Legacy behavior"}
	rows := []*types.Message{legacy, answer}
	// A normal history HTTP request has identity, but no per-QA admission grant.
	freshHTTP := context.WithValue(ctx, types.WebWorkspaceAccessContextKey, nil)
	require.Equal(t, answer.Content, service.authorizeScopedMessageBodies(freshHTTP, rows)[1].Content)
	originalResolver := service.webWorkspaces
	service.webWorkspaces = originalResolver.WithKnowledgePolicy(webQAPolicy{
		"a": {Mode: access.WebDocumentsNone},
	})
	require.Empty(t, service.authorizeScopedMessageBodies(freshHTTP, rows)[1].Content,
		"the common resolver policy also constrains fresh HTTP history reads")
	require.Nil(t, originalResolver.KnowledgePolicy(), "configuration copies do not mutate an injected resolver")
	service.webWorkspaces = originalResolver
	require.Empty(t, service.authorizeScopedMessageBodies(ctx, rows)[1].Content,
		"a detached admission grant without the exact read scope cannot become a fresh grant")
	user.IsActive = false
	denied := service.authorizeScopedMessageBodies(freshHTTP, rows)
	require.Len(t, denied, 2)
	require.Same(t, legacy, denied[0])
	require.Equal(t, answer.ID, denied[1].ID)
	require.Empty(t, denied[1].Content)
	require.Empty(t, denied[1].AgentSteps)
	require.False(t, denied[1].ExecutionContext.KnowledgeEvidenceVerified)
	require.Equal(t, "Controlled source answer", answer.Content, "stored row must not be mutated")
	require.Empty(t, service.authorizeScopedMessageBodies(context.Background(), rows)[1].Content)
}

func TestScopedRedactedMessagePreservesUsageFinality(t *testing.T) {
	service := &messageService{}
	for _, partial := range []bool{true, false} {
		usage := &types.TokenUsage{TotalTokens: 7}
		row := &types.Message{
			Role: "assistant", Content: "restricted answer", Usage: usage,
			KnowledgeReferences: types.References{{}}, AgentSteps: types.AgentSteps{{}},
			ExecutionContext: types.MessageExecutionContext{
				KnowledgeScope: &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces},
				UsagePartial:   partial,
				ExecutionTerminal: &types.MessageExecutionTerminal{
					State: "failed", Code: "cancelled", Usage: usage, UsagePartial: partial, UsageComplete: !partial,
				},
			},
		}
		got := service.authorizeScopedMessageBodies(context.Background(), []*types.Message{row})[0]
		require.NotSame(t, row, got)
		require.Empty(t, got.Content)
		require.Empty(t, got.KnowledgeReferences)
		require.Empty(t, got.AgentSteps)
		require.Equal(t, usage, got.Usage)
		require.Equal(t, partial, got.ExecutionContext.UsagePartial)
		require.NotNil(t, got.ExecutionTerminal)
		require.Equal(t, partial, got.ExecutionTerminal.UsagePartial)
		require.Equal(t, !partial, got.ExecutionTerminal.UsageComplete)
	}
}
