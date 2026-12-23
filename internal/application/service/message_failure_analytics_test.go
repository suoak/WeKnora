package service

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestFailureTurnAnalyticsRecordIsIdempotentAndSkipsUnknownUsage(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "analytics.db")), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(
		&types.ModelUsageEvent{}, &types.UsageResourceLink{}, &types.SystemSetting{},
	))
	service := NewUsageAnalyticsService(repository.NewUsageAnalyticsRepository(db))
	ctx := types.WithPrincipal(context.Background(), types.Principal{
		Type: types.PrincipalWebUser, ID: "failure-user",
	})
	message := &types.Message{
		ID: "assistant-failed", SessionID: "session-1", RequestID: "request-1", Channel: "web",
		Usage: &types.TokenUsage{PromptTokens: 5, CompletionTokens: 2, TotalTokens: 7},
	}
	require.NoError(t, service.RecordAssistantTurn(ctx, 42, message))
	require.NoError(t, service.RecordAssistantTurn(ctx, 42, message))

	var events int64
	require.NoError(t, db.Model(&types.ModelUsageEvent{}).Count(&events).Error)
	require.Equal(t, int64(1), events, "duplicate failure completion must not double-record a turn")
	var stored types.ModelUsageEvent
	require.NoError(t, db.Where("event_key = ?", "message:assistant-failed").First(&stored).Error)
	require.Equal(t, uint64(42), stored.TenantID)
	require.Equal(t, int64(7), stored.TotalTokens)

	unknown := &types.Message{ID: "assistant-unknown", SessionID: "session-1"}
	require.NoError(t, service.RecordAssistantTurn(ctx, 42, unknown))
	require.NoError(t, db.Model(&types.ModelUsageEvent{}).Count(&events).Error)
	require.Equal(t, int64(1), events, "unknown usage must not create a zero-token analytics event")
}
