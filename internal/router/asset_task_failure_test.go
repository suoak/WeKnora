package router

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/journal"
	"github.com/Tencent/WeKnora/internal/middleware/asynqdl"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type assetFailureRaceRepository struct {
	interfaces.KnowledgeRepository
	db *gorm.DB
}

func (r assetFailureRaceRepository) AssetTaskContext(
	ctx context.Context, tenant uint64, id, chunk string, version int64,
) (context.Context, bool, error) {
	return r.KnowledgeRepository.(interface {
		AssetTaskContext(context.Context, uint64, string, string, int64) (context.Context, bool, error)
	}).AssetTaskContext(ctx, tenant, id, chunk, version)
}

func (r assetFailureRaceRepository) UpdateKnowledgeForTransfer(
	ctx context.Context, before, after *types.Knowledge,
) error {
	if err := r.db.Model(&journal.Record{}).Where("knowledge_id=?", before.ID).Update("version", 5).Error; err != nil {
		return err
	}
	return r.KnowledgeRepository.UpdateKnowledgeForTransfer(ctx, before, after)
}

func TestAssetFinalFailureRequiresPersistedTaskGeneration(t *testing.T) {
	for _, tc := range []struct {
		name            string
		version         int64
		attempt, latest int
		tenant          uint64
		race, failed    bool
	}{
		{name: "legacy-cannot-adopt-restored", version: 0, tenant: 7, attempt: 1, latest: 1},
		{name: "stale-final-retry-after-restore", version: 1, tenant: 7, attempt: 1, latest: 1},
		{name: "pre-trash-new-attempt", version: 1, tenant: 7, attempt: 1, latest: 2},
		{name: "current-generation-old-attempt", version: 3, tenant: 7, attempt: 1, latest: 2},
		{name: "wrong-tenant", version: 3, tenant: 8, attempt: 2, latest: 2},
		{name: "current-generation-failure", version: 3, tenant: 7, attempt: 2, latest: 2, failed: true},
		{name: "transition-before-status-CAS", version: 3, tenant: 7, attempt: 2, latest: 2, race: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "failure.db")), &gorm.Config{})
			require.NoError(t, err)
			conn, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, conn.Close()) })
			require.NoError(t, db.AutoMigrate(&types.Knowledge{}, &journal.Record{}))
			require.NoError(t, db.Create(&types.Knowledge{ID: "doc", TenantID: 7, KnowledgeBaseID: "kb",
				ParseStatus: types.ParseStatusProcessing}).Error)
			require.NoError(t, db.Create(&journal.Record{
				TenantID: 7, KnowledgeID: "doc", State: assetlifecycle.Active, Version: 3,
			}).Error)
			db, err = types.EnableAssetLifecycleGuards(db)
			require.NoError(t, err)
			var repo interfaces.KnowledgeRepository = repository.NewKnowledgeRepository(db)
			if tc.race {
				repo = assetFailureRaceRepository{KnowledgeRepository: repo, db: db}
			}
			tracker := &attemptTracker{latest: tc.latest}
			callback := newDeadLetterKnowledgeFailer(transferFailureKnowledge{repo: repo}, tracker)
			payload, err := json.Marshal(types.DocumentProcessPayload{
				AssetTaskContext: types.AssetTaskContext{LifecycleVersion: tc.version}, TenantID: tc.tenant,
				KnowledgeID: "doc", KnowledgeBaseID: "kb", Attempt: tc.attempt,
			})
			require.NoError(t, err)
			// A newer request/handler snapshot must never authorize this payload.
			ctx := types.WithAssetTaskFence(context.Background(), "doc", 3)
			failure := errors.New("provider unavailable")
			// Direct middleware invocation without retry metadata follows its final
			// attempt path, so this exercises the final-retry callback itself.
			failedHandler := asynq.HandlerFunc(func(context.Context, *asynq.Task) error {
				return failure
			})
			finalRetry := asynqdl.MiddlewareWithCallback(nil, callback)(failedHandler)
			require.ErrorIs(t, finalRetry.ProcessTask(ctx, asynq.NewTask(types.TypeDocumentProcess, payload)), failure)
			var row types.Knowledge
			require.NoError(t, db.First(&row, "id=?", "doc").Error)
			if tc.failed {
				require.Equal(t, types.ParseStatusFailed, row.ParseStatus)
				require.Contains(t, row.ErrorMessage, "provider unavailable")
				require.Equal(t, []finalizedAttempt{{"doc", tc.attempt, types.SpanStatusFailed}}, tracker.finalized)
			} else {
				require.Equal(t, types.ParseStatusProcessing, row.ParseStatus)
				require.Empty(t, row.ErrorMessage)
				require.Empty(t, tracker.finalized)
			}
			require.Equal(t, tc.latest, tracker.latest)
		})
	}
}

func TestAssetFinalFailureFailsClosedWithoutInstalledGuard(t *testing.T) {
	for _, absent := range []bool{true, false} {
		name := "not-installed"
		if absent {
			name = "absent"
		}
		t.Run(name, func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "guard.db")), &gorm.Config{})
			require.NoError(t, err)
			conn, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, conn.Close()) })
			require.NoError(t, db.AutoMigrate(&types.Knowledge{}))
			require.NoError(t, db.Create(&types.Knowledge{ID: "doc", TenantID: 7, KnowledgeBaseID: "kb",
				ParseStatus: types.ParseStatusProcessing}).Error)
			var repo interfaces.KnowledgeRepository = repository.NewKnowledgeRepository(db)
			if absent {
				// Expose the repository contract without the optional lifecycle guard.
				repo = struct{ interfaces.KnowledgeRepository }{repo}
			}
			tracker := &attemptTracker{latest: 2}
			callback := newDeadLetterKnowledgeFailer(transferFailureKnowledge{repo: repo}, tracker)
			payload, err := json.Marshal(types.DocumentProcessPayload{TenantID: 7, KnowledgeID: "doc",
				KnowledgeBaseID: "kb", Attempt: 2})
			require.NoError(t, err)
			callback(context.Background(), asynq.NewTask(types.TypeDocumentProcess, payload), errors.New("timeout"))
			var row types.Knowledge
			require.NoError(t, db.First(&row, "id=?", "doc").Error)
			require.Equal(t, types.ParseStatusProcessing, row.ParseStatus)
			require.Empty(t, row.ErrorMessage)
			require.Empty(t, tracker.finalized)
		})
	}
}
