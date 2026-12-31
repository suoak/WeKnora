package repository

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func pendingPairFixture(t *testing.T) (*messageRepository, *gorm.DB,
	interfaces.PendingInputKey, *types.Message, *types.Message,
) {
	t.Helper()
	repo, db := newMessageRepositoryForForkTest(t)
	require.NoError(t, db.AutoMigrate(&types.Session{}))
	connection, err := db.DB()
	require.NoError(t, err)
	connection.SetMaxOpenConns(1) // A shared SQLite :memory: database, not separate connection-local databases.
	t.Cleanup(func() { _ = connection.Close() })
	require.NoError(t, db.Session(&gorm.Session{SkipHooks: true}).Create(&types.Session{ID: "s", TenantID: 1}).Error)
	require.NoError(t, db.Session(&gorm.Session{SkipHooks: true}).Create(&types.Message{
		ID: "m", SessionID: "s", Role: "assistant", RequestID: "r",
	}).Error)
	key := interfaces.PendingInputKey{
		TenantID: 1, SessionID: "s",
		SourceMessage: "m", SourceRun: "r", EventID: "event",
	}
	u, a, request := key.IDs()
	user := &types.Message{
		ID: u, SessionID: "s", RequestID: request, Role: "user",
		Content: "queued task", IsCompleted: true, CreatedAt: time.Now(), Channel: "web",
	}
	assistant := &types.Message{ID: a, SessionID: "s", RequestID: request, Role: "assistant", CreatedAt: time.Now()}
	return repo, db, key, user, assistant
}

func TestPendingInputStableMessagePairActualReadbackAndConcurrency(t *testing.T) {
	repo, db, key, user, assistant := pendingPairFixture(t)
	var wait sync.WaitGroup
	start := make(chan struct{})
	errors := make(chan error, 2)
	for range 2 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			_, _, err := repo.PersistPendingInputPair(t.Context(), key, user, assistant)
			errors <- err
		}()
	}
	close(start)
	wait.Wait()
	for range 2 {
		require.NoError(t, <-errors)
	}
	var count int64
	require.NoError(t, db.Model(&types.Message{}).Count(&count).Error)
	require.Equal(t, int64(3), count, "one original row and one complete stable pair")
	for _, input := range []*types.Message{user, assistant} {
		row, err := repo.GetMessage(t.Context(), "s", input.ID)
		require.NoError(t, err)
		require.Equal(t, input.ID, row.ID, "actual stored primary key survives the unchanged global hook")
		require.Equal(t, input.RequestID, row.RequestID)
		require.Equal(t, input.Role, row.Role)
		require.Equal(t, "s", row.SessionID)
		require.NotNil(t, row.MentionedItems, "the original hook's data initialization still runs")
	}
	ordinary, err := repo.CreateMessage(t.Context(), &types.Message{ID: user.ID, SessionID: "s", Role: "user"})
	require.NoError(t, err)
	require.NotEqual(t, user.ID, ordinary.ID, "ordinary create retains its original ID hook")
}

func TestPendingInputStablePairRejectsPartialConflictAndOwnership(t *testing.T) {
	for _, mode := range []string{"partial", "conflict", "source_run", "tenant", "owner", "assistant_insert_failure"} {
		t.Run(mode, func(t *testing.T) {
			repo, db, key, user, assistant := pendingPairFixture(t)
			switch mode {
			case "partial":
				require.NoError(t, db.Session(&gorm.Session{SkipHooks: true}).Create(user).Error)
			case "conflict":
				wrong := *user
				wrong.SessionID = "elsewhere"
				require.NoError(t, db.Session(&gorm.Session{SkipHooks: true}).Create(&wrong).Error)
			case "source_run":
				key.SourceRun = "stale"
			case "tenant":
				key.TenantID = 2
			case "owner":
				require.NoError(t, db.Model(&types.Session{}).Where("id = ?", "s").Update("user_id", "other").Error)
			case "assistant_insert_failure":
				sql := fmt.Sprintf("CREATE TRIGGER reject_pending_assistant BEFORE INSERT ON messages "+
					"WHEN NEW.id='%s' BEGIN SELECT RAISE(ABORT, 'fixture assistant failure'); END", assistant.ID)
				require.NoError(t, db.Exec(sql).Error)
			}
			if mode == "source_run" || mode == "tenant" {
				user.ID, assistant.ID, user.RequestID = key.IDs()
				assistant.RequestID = user.RequestID
			}
			_, _, err := repo.PersistPendingInputPair(t.Context(), key, user, assistant)
			require.Error(t, err)
			if mode == "partial" || mode == "conflict" {
				require.ErrorIs(t, err, access.ErrForbidden)
			}
			if mode == "source_run" || mode == "tenant" || mode == "owner" {
				require.ErrorIs(t, err, gorm.ErrRecordNotFound,
					"actual source or session lookup rejects the new namespace")
			}
			var count int64
			require.NoError(t, db.Model(&types.Message{}).Where("id = ?", assistant.ID).Count(&count).Error)
			require.Zero(t, count)
			if mode == "assistant_insert_failure" {
				require.NoError(t, db.Model(&types.Message{}).Where("id = ?", user.ID).Count(&count).Error)
				require.Zero(t, count, "failure of the second insert rolls back the first inside the same transaction")
			}
		})
	}
}
