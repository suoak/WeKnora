package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type streamProofRepo struct {
	interfaces.MessageRepository
	message *types.Message
	writes  int
}

type streamProofSessionRepo struct{ deleteSessionRepo }

func (*streamProofSessionRepo) GetIMPlatform(context.Context, uint64, string) (string, error) {
	return "", nil
}

func (r *streamProofRepo) GetMessageStreamAuth(context.Context, string, string) (*types.Message, error) {
	return r.message, nil
}

func (r *streamProofRepo) UpdatePendingMessageEvidence(context.Context, string, string, types.References) error {
	r.writes++
	return nil
}

func (r *streamProofRepo) ClearMessageEvidence(context.Context, string, string) error { return nil }

func TestWebPendingStreamEvidenceLiveGateAndProjection(t *testing.T) {
	ctx, session, req, kbs, user := webQAFixture(t, &types.KnowledgeScope{
		Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
	})
	scoped, err := session.prepareWebKnowledgeQA(ctx, req)
	require.NoError(t, err)
	scope, _, err := access.WebKnowledgeReadScopeFromContext(scoped)
	require.NoError(t, err)
	doc, err := session.knowledgeService.GetKnowledgeByIDOnly(scoped, "a-allowed")
	require.NoError(t, err)
	require.NoError(t, scope.CheckDocument(scoped, doc))
	evidence, err := scope.EvidenceSnapshot(scoped)
	require.NoError(t, err)
	repo := &streamProofRepo{message: &types.Message{
		ID: "answer", SessionID: "session", Role: "assistant",
		Content: "secret answer", ExecutionContext: types.MessageExecutionContext{
			KnowledgeScope:    &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces},
			KnowledgeEvidence: evidence, KnowledgeEvidenceVerified: true,
		}, KnowledgeReferences: types.References{
			{KnowledgeID: "a-allowed", KnowledgeBaseID: "a", Content: "secret source"},
		},
	}}
	service := &messageService{
		messageRepo: repo, sessionRepo: &streamProofSessionRepo{},
		kbService: kbs, knowService: session.knowledgeService,
		webWorkspaces: access.NewWebWorkspaceAccessResolver(webQAUser{user: user}, webQAMembers{}, webQATenants{}),
	}
	fresh := context.WithValue(ctx, types.WebWorkspaceAccessContextKey, nil)
	projection, err := service.GetMessageStreamAuth(fresh, "session", "answer")
	require.NoError(t, err)
	require.Empty(t, projection.Content)
	require.Empty(t, projection.KnowledgeReferences[0].Content)
	projection.KnowledgeReferences[0].KnowledgeID = "changed"
	require.Equal(t, "a-allowed", repo.message.KnowledgeReferences[0].KnowledgeID)
	require.NoError(t, service.UpdatePendingMessageEvidence(fresh, "session", "answer", evidence))
	require.Equal(t, 1, repo.writes)
	require.False(t, repo.message.IsCompleted, "authorization projection never changes stored pending status")
	user.IsActive = false
	require.Error(t, service.UpdatePendingMessageEvidence(fresh, "session", "answer", evidence))
	require.Equal(t, 1, repo.writes, "revoked principal fails before storage mutation")
}
