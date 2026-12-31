package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestPublicationOverallTimeoutRealHistoryHTTPKeepsFailureWithoutSources(t *testing.T) {
	ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(1))
	ctx = context.WithValue(ctx, types.UserIDContextKey, "history-owner")
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: "history-owner"})
	ctx = types.WithCaller(ctx, types.Caller{TenantID: 1, UserID: "history-owner", Role: types.TenantRoleOwner})
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	conn, err := db.DB()
	require.NoError(t, err)
	conn.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	require.NoError(t, db.AutoMigrate(&types.Session{}, &types.Message{}, &types.MessageArtifactRecord{}))
	require.NoError(t, db.Exec("CREATE TABLE im_channel_sessions (session_id TEXT NOT NULL, platform TEXT)").Error)
	seed := db.Session(&gorm.Session{SkipHooks: true})
	require.NoError(t, seed.Create(&types.Session{ID: "history-session", TenantID: 1, UserID: "history-owner"}).Error)
	row := &types.Message{
		ID: "history-answer", SessionID: "history-session", RequestID: "history-run", Role: "assistant",
		ExecutionContext: types.MessageExecutionContext{
			KnowledgeScope:            &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces},
			KnowledgeEvidenceVerified: true,
		},
	}
	require.NoError(t, seed.Create(row).Error)
	repo := repository.NewMessageRepository(db)
	messages := service.NewMessageService(repo, repository.NewSessionRepository(db), nil, nil, nil, nil, nil, nil)
	evidence := messages.(interfaces.MessageStreamEvidenceService)
	require.NoError(t, evidence.ClearMessageEvidence(ctx, row.SessionID, row.ID))
	failure := &types.MessageExecutionTerminal{
		State: types.MessageExecutionTerminalStateFailed, Code: "deadline_exceeded", Stage: "agent_execution",
		StopReason: "overall_deadline", DeadlineOrigin: "retrieval_overall",
	}
	payload, err := json.Marshal(failure)
	require.NoError(t, err)
	require.NoError(t, messages.(interfaces.MessageFailureTerminalService).FinalizeMessageFailure(
		ctx, row.SessionID, row.ID, row.RequestID, payload))
	stored, err := repo.GetMessage(ctx, row.SessionID, row.ID)
	require.NoError(t, err)
	require.Equal(t, "deadline_exceeded", stored.ExecutionContext.ExecutionTerminal.Code)
	router := newMessageTestRouter(messages)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
		"/messages/history-session/load?resource_urls=handle", nil).WithContext(ctx))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var result struct{ Data []*types.Message }
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
	require.Len(t, result.Data, 1)
	loaded := result.Data[0]
	require.NotNil(t, loaded.ExecutionTerminal)
	require.Equal(t, "deadline_exceeded", loaded.ExecutionTerminal.Code)
	require.Equal(t, "retrieval_overall", loaded.ExecutionTerminal.DeadlineOrigin)
	require.True(t, loaded.IsCompleted)
	require.False(t, loaded.ExecutionContext.KnowledgeEvidenceVerified)
	require.Empty(t, loaded.Content)
	require.Empty(t, loaded.KnowledgeReferences)
	require.Empty(t, loaded.AgentSteps)
	other := context.WithValue(ctx, types.UserIDContextKey, "another-owner")
	other = types.WithPrincipal(other, types.Principal{Type: types.PrincipalWebUser, ID: "another-owner"})
	other = types.WithCaller(other, types.Caller{TenantID: 1, UserID: "another-owner", Role: types.TenantRoleOwner})
	denied := httptest.NewRecorder()
	router.ServeHTTP(denied, httptest.NewRequest(http.MethodGet,
		"/messages/history-session/load?resource_urls=handle", nil).WithContext(other))
	require.Equal(t, http.StatusNotFound, denied.Code)
}
