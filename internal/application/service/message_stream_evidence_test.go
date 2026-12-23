package service

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	apperrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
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

func TestWebFinalizeMessageFailureRejectsWrongOwnerSessionAndRequest(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "stream-evidence.db")), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&types.Session{}, &types.Message{}, &types.MessageArtifactRecord{}))

	session := &types.Session{ID: "session-owned", TenantID: 1, UserID: "alice", Title: "owned"}
	require.NoError(t, db.Create(session).Error)
	message := &types.Message{
		SessionID: session.ID, RequestID: "request-bound", Role: "assistant",
		ExecutionContext: types.MessageExecutionContext{
			KnowledgeScope: &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces},
		},
	}
	require.NoError(t, db.Create(message).Error)
	messageRepo := repository.NewMessageRepository(db)
	evidenceRepo := messageRepo.(interfaces.MessageStreamEvidenceRepository)
	require.NoError(t, evidenceRepo.UpdatePendingMessageEvidence(
		context.Background(), session.ID, message.ID, types.References{}))
	require.NoError(t, evidenceRepo.ClearMessageEvidence(context.Background(), session.ID, message.ID))

	svc := &messageService{
		messageRepo: messageRepo,
		sessionRepo: repository.NewSessionRepository(db),
	}
	payload, err := json.Marshal(types.MessageExecutionTerminal{
		State: types.MessageExecutionTerminalStateFailed, Code: "execution_error", Stage: "agent_execution",
	})
	require.NoError(t, err)

	aliceCtx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(1))
	aliceCtx = context.WithValue(aliceCtx, types.UserIDContextKey, "alice")
	bobCtx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(1))
	bobCtx = context.WithValue(bobCtx, types.UserIDContextKey, "bob")

	assertUnchanged := func() {
		t.Helper()
		projection, err := evidenceRepo.GetMessageStreamAuth(context.Background(), session.ID, message.ID)
		require.NoError(t, err)
		require.Nil(t, projection.ExecutionContext.ExecutionTerminal)
		require.Nil(t, projection.Usage)
	}
	require.ErrorIs(t, svc.FinalizeMessageFailure(
		bobCtx, session.ID, message.ID, "request-bound", payload), apperrors.ErrSessionNotFound,
		"another user's session must be rejected before the finalizer")
	assertUnchanged()
	require.ErrorIs(t, svc.FinalizeMessageFailure(
		aliceCtx, "session-other", message.ID, "request-bound", payload), apperrors.ErrSessionNotFound,
		"wrong session must be rejected before the finalizer")
	assertUnchanged()
	require.ErrorIs(t, svc.FinalizeMessageFailure(
		aliceCtx, session.ID, message.ID, "request-other", payload), access.ErrForbidden,
		"wrong request must be rejected by the bound repository write")
	assertUnchanged()
	require.NoError(t, svc.FinalizeMessageFailure(
		aliceCtx, session.ID, message.ID, "request-bound", payload))
	projection, err := evidenceRepo.GetMessageStreamAuth(context.Background(), session.ID, message.ID)
	require.NoError(t, err)
	require.NotNil(t, projection.ExecutionContext.ExecutionTerminal)
	require.Equal(t, "request-bound", projection.ExecutionContext.ExecutionTerminal.RequestID)
}
