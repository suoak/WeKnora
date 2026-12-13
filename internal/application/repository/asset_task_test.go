package repository

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/journal"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestAssetTaskAdmissionPinsChunkOwnerTenantAndLifecycleVersion(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "tasks.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&types.Knowledge{}, &types.Chunk{}, &journal.Record{}))
	for _, id := range []string{"doc", "other"} {
		require.NoError(t, db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,metadata,custom_metadata)
VALUES(?,7,'kb','{}','{}')`, id).Error)
	}
	require.NoError(t, db.Create(&types.Chunk{ID: "chunk", TenantID: 7, KnowledgeID: "doc"}).Error)
	require.NoError(t, db.Create(&journal.Record{
		TenantID: 7, KnowledgeID: "doc", State: assetlifecycle.Active, Version: 3,
	}).Error)
	db, err = types.EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	repo := &knowledgeRepository{db: db}
	for _, c := range []struct {
		name    string
		tenant  uint64
		id      string
		version int64
		denial  error
	}{
		{"resolved-owner", 7, "", 3, nil},
		{"same-owner", 7, "doc", 3, nil},
		{"wrong-owner", 7, "other", 3, types.ErrAssetNotVisible},
		{"wrong-tenant", 8, "doc", 3, types.ErrAssetNotVisible},
		{"legacy-task-after-restore", 7, "doc", 0, types.ErrAssetTaskSuperseded},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, installed, err := repo.AssetTaskContext(context.Background(), c.tenant, c.id, "chunk", c.version)
			require.True(t, installed)
			if c.denial != nil {
				require.ErrorIs(t, err, c.denial)
				return
			}
			require.NoError(t, err)
			id, version, fenced := types.AssetTaskFence(ctx)
			require.True(t, fenced)
			require.Equal(t, "doc", id)
			require.EqualValues(t, 3, version)
		})
	}
	// Destructive legacy jobs remain blocked even after the asset is active.
	require.ErrorIs(t, repo.CheckAssetDestructiveTask(context.Background(), 7, "kb", nil),
		types.ErrAssetTaskSuperseded)
}
