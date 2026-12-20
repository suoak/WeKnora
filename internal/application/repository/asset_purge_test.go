package repository

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestAssetPurgeRepositoryCannotDestroyFormalKnowledge(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "purge.db")), &gorm.Config{})
	require.NoError(t, err)
	conn, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, db.Exec("CREATE TABLE knowledges(id TEXT PRIMARY KEY,tenant_id BIGINT)").Error)
	require.NoError(t, db.Exec("INSERT INTO knowledges VALUES('formal',7)").Error)
	db, err = types.EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	repo := NewKnowledgeRepository(db)
	require.ErrorIs(t, repo.HardDeleteKnowledge(context.Background(), 7, "formal"), types.ErrAssetPurgeDisabled)
	require.ErrorIs(t, repo.HardDeleteKnowledgeList(context.Background(), 7, []string{"formal"}),
		types.ErrAssetPurgeDisabled)
	require.NoError(t, repo.HardDeleteKnowledge(context.Background(), 7, "missing"))
	require.NoError(t, repo.HardDeleteKnowledge(context.Background(), 8, "formal"))
	var count int64
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM knowledges").Scan(&count).Error)
	require.EqualValues(t, 1, count)
}
