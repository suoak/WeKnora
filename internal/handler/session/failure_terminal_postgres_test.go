package session

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func openFailureTerminalPostgres(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("WEKNORA_REPOSITORY_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set WEKNORA_REPOSITORY_TEST_POSTGRES_DSN for PostgreSQL failure terminal tests")
	}
	cfg := &gorm.Config{DisableForeignKeyConstraintWhenMigrating: true}
	adminDB, err := gorm.Open(postgres.Open(dsn), cfg)
	require.NoError(t, err)
	adminSQL, err := adminDB.DB()
	require.NoError(t, err)
	schema := "failure_terminal_handler_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	require.NoError(t, adminDB.Exec("CREATE SCHEMA "+schema).Error)
	t.Cleanup(func() {
		require.NoError(t, adminDB.Exec("DROP SCHEMA "+schema+" CASCADE").Error)
		require.NoError(t, adminSQL.Close())
	})
	separator := " "
	if strings.Contains(dsn, "://") {
		separator = "?"
		if strings.Contains(dsn, "?") {
			separator = "&"
		}
	}
	db, err := gorm.Open(postgres.Open(dsn+separator+"search_path="+schema), cfg)
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(
		&types.Session{}, &types.Message{}, &types.MessageArtifactRecord{},
		&types.ModelUsageEvent{}, &types.UsageResourceLink{}, &types.SystemSetting{},
	))
	// The real session read checks IM origin before applying console access
	// policy. These Web fixtures have no IM mapping, but need the queried table.
	require.NoError(t, db.Exec(
		"CREATE TABLE im_channel_sessions (session_id VARCHAR(36) NOT NULL, platform VARCHAR(20) NOT NULL)",
	).Error)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	return db
}

// A trusted pending pair has already been bound in the lifecycle/queue before
// it is copied into this isolated DB. Production BeforeCreate always assigns a
// new UUID, so run normal initialization on detached rows, restore only the
// bound ID, and prevent a second hook invocation for this fixture insert only.
func seedBoundPendingFailureFixture(t *testing.T, db *gorm.DB, session *types.Session,
	messages ...*types.Message,
) {
	t.Helper()
	sessionID := session.ID
	require.NotEmpty(t, sessionID)
	sessionRow := *session
	require.NoError(t, sessionRow.BeforeCreate(db))
	sessionRow.ID = sessionID
	seed := db.Session(&gorm.Session{SkipHooks: true})
	require.NoError(t, seed.Create(&sessionRow).Error)
	var storedSession types.Session
	require.NoError(t, db.First(&storedSession, "id = ?", sessionID).Error)
	require.Equal(t, sessionID, storedSession.ID)
	require.Equal(t, session.TenantID, storedSession.TenantID)
	require.Equal(t, session.UserID, storedSession.UserID)
	require.Equal(t, sessionID, session.ID, "DB initialization must not mutate the bound session pointer")
	for _, message := range messages {
		messageID, requestID := message.ID, message.RequestID
		require.NotEmpty(t, messageID)
		require.NotEmpty(t, requestID)
		require.Equal(t, sessionID, message.SessionID)
		row := *message
		require.NoError(t, row.BeforeCreate(db))
		require.NotNil(t, row.Artifacts, "retain initialization of non-column artifact state too")
		row.ID = messageID
		require.NoError(t, seed.Create(&row).Error)
		var stored types.Message
		require.NoError(t, db.First(&stored, "id = ? AND session_id = ? AND request_id = ?",
			messageID, sessionID, requestID).Error)
		require.Equal(t, messageID, stored.ID)
		require.Equal(t, sessionID, stored.SessionID)
		require.Equal(t, requestID, stored.RequestID)
		require.Equal(t, message.Role, stored.Role)
		require.NotNil(t, stored.KnowledgeReferences, "normal BeforeCreate collection initialization is retained")
		require.NotNil(t, stored.AgentSteps)
		require.NotNil(t, stored.MentionedItems)
		require.NotNil(t, stored.Images)
		require.NotNil(t, stored.Attachments)
		require.Equal(t, messageID, message.ID, "DB initialization must not mutate the bound message pointer")
		require.Equal(t, sessionID, message.SessionID)
		require.Equal(t, requestID, message.RequestID)
	}
	platform, err := repository.NewSessionRepository(db).GetIMPlatform(
		context.Background(), session.TenantID, sessionID)
	require.NoError(t, err, "real session-origin lookup must not ignore a missing-table error")
	require.Empty(t, platform, "this fixture remains an owned Web session")
}

func createSealedFailureMessage(
	ctx context.Context, t *testing.T, db *gorm.DB, session *types.Session, requestID string,
) *types.Message {
	t.Helper()
	message := &types.Message{
		SessionID: session.ID, RequestID: requestID, Role: "assistant",
		ExecutionContext: types.MessageExecutionContext{
			KnowledgeScope: &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces},
		},
	}
	require.NoError(t, db.Create(message).Error)
	repo := repository.NewMessageRepository(db).(interfaces.MessageStreamEvidenceRepository)
	require.NoError(t, repo.ClearMessageEvidence(ctx, session.ID, message.ID))
	return message
}

func countFailureAnalytics(t *testing.T, db *gorm.DB, messageID string) int64 {
	t.Helper()
	var count int64
	require.NoError(t, db.Model(&types.ModelUsageEvent{}).
		Where("event_key = ?", "message:"+messageID).Count(&count).Error)
	return count
}

func TestWebHandlerFailureTerminalPostgres(t *testing.T) {
	db := openFailureTerminalPostgres(t)
	ctx := types.WithPrincipal(
		types.WithCaller(context.Background(), types.Caller{
			TenantID: 1, UserID: "user-a", Role: types.TenantRoleOwner,
		}),
		types.Principal{Type: types.PrincipalWebUser, ID: "user-a"},
	)
	ctx = context.WithValue(ctx, types.TenantIDContextKey, uint64(1))
	ctx = context.WithValue(ctx, types.UserIDContextKey, "user-a")

	session := &types.Session{ID: "pg-failure-session", TenantID: 1, UserID: "user-a", Title: "pg"}
	require.Nil(t, ctx.Value(types.SessionTenantIDContextKey))
	require.NoError(t, db.Create(session).Error)
	messageRepo := repository.NewMessageRepository(db)
	evidenceRepo := messageRepo.(interfaces.MessageStreamEvidenceRepository)
	messageService := service.NewMessageService(
		messageRepo, repository.NewSessionRepository(db), nil, nil, nil, nil, nil, nil,
	)
	analytics := service.NewUsageAnalyticsService(repository.NewUsageAnalyticsRepository(db))
	h := &Handler{messageService: messageService, usageAnalytics: analytics}

	// Real repository seal -> completion defer twice -> one failure terminal and
	// one real analytics row for the known provider usage.
	message := createSealedFailureMessage(ctx, t, db, session, "pg-request")
	assistant := *message
	assistant.Usage = &types.TokenUsage{PromptTokens: 120, CompletionTokens: 30, TotalTokens: 150}
	streamCtx := &sseStreamContext{assistantMessage: &assistant, analyticsTenantID: session.TenantID}
	streamCtx.setFailureTerminal(&types.MessageExecutionTerminal{
		State: types.MessageExecutionTerminalStateFailed, Code: "deadline_exceeded",
		Stage: "agent_execution", StopReason: "retrieval_deadline", DeadlineOrigin: "retrieval_child",
	})
	h.completeStreamAssistantMessage(ctx, streamCtx, "", "")
	h.completeStreamAssistantMessage(ctx, streamCtx, "", "")
	projection, err := evidenceRepo.GetMessageStreamAuth(ctx, session.ID, message.ID)
	require.NoError(t, err)
	require.True(t, projection.IsCompleted)
	require.NotNil(t, projection.ExecutionContext.ExecutionTerminal)
	require.Equal(t, "deadline_exceeded", projection.ExecutionContext.ExecutionTerminal.Code)
	require.Equal(t, "pg-request", projection.ExecutionContext.ExecutionTerminal.RequestID)
	require.NotNil(t, projection.Usage)
	require.Equal(t, 150, projection.Usage.TotalTokens)
	require.Equal(t, int64(1), countFailureAnalytics(t, db, message.ID),
		"duplicate defer must record failed-turn analytics once")
	var stored types.Message
	require.NoError(t, db.Where("id = ?", message.ID).First(&stored).Error)
	require.Empty(t, stored.Content, "late completion must not reopen sealed answer content")

	// Unknown usage is persisted as usage_complete=false and creates no
	// zero-token analytics event.
	unknown := createSealedFailureMessage(ctx, t, db, session, "pg-unknown-request")
	unknownAssistant := *unknown
	unknownStream := &sseStreamContext{assistantMessage: &unknownAssistant, analyticsTenantID: session.TenantID}
	unknownStream.setFailureTerminal(&types.MessageExecutionTerminal{
		State: types.MessageExecutionTerminalStateFailed, Code: "cancelled", Stage: "agent_execution",
	})
	h.completeStreamAssistantMessage(ctx, unknownStream, "", "")
	h.completeStreamAssistantMessage(ctx, unknownStream, "", "")
	unknownProjection, err := evidenceRepo.GetMessageStreamAuth(ctx, session.ID, unknown.ID)
	require.NoError(t, err)
	require.NotNil(t, unknownProjection.ExecutionContext.ExecutionTerminal)
	require.False(t, unknownProjection.ExecutionContext.ExecutionTerminal.UsageComplete)
	require.Nil(t, unknownProjection.Usage)
	require.Zero(t, countFailureAnalytics(t, db, unknown.ID),
		"unknown usage must not create a zero-token analytics event")

	// A mismatched request identity is refused by the repository finalizer and
	// never records analytics or terminal metadata.
	wrongRequest := createSealedFailureMessage(ctx, t, db, session, "pg-request-bound")
	wrongAssistant := *wrongRequest
	wrongAssistant.RequestID = "pg-request-other"
	wrongStream := &sseStreamContext{assistantMessage: &wrongAssistant, analyticsTenantID: session.TenantID}
	wrongStream.setFailureTerminal(&types.MessageExecutionTerminal{
		State: types.MessageExecutionTerminalStateFailed, Code: "execution_error", Stage: "agent_execution",
		Usage: &types.TokenUsage{PromptTokens: 5, CompletionTokens: 2, TotalTokens: 7},
	})
	h.completeStreamAssistantMessage(ctx, wrongStream, "", "")
	wrongProjection, err := evidenceRepo.GetMessageStreamAuth(ctx, session.ID, wrongRequest.ID)
	require.NoError(t, err)
	require.Nil(t, wrongProjection.ExecutionContext.ExecutionTerminal)
	require.Zero(t, countFailureAnalytics(t, db, wrongRequest.ID))
}
