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

func TestAssetSourceSuppressionUsesExactIdentityAndFailsOnDatabaseError(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "sources.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.Exec(`CREATE TABLE knowledge_sync_suppressions(
tenant_id BIGINT,data_source_id TEXT,external_id TEXT,released_at DATETIME);
INSERT INTO knowledge_sync_suppressions VALUES(7,'source','external',NULL),
(7,'source','released','2026-12-01')`).Error)
	db, err = types.EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	repo := &DataSourceRepository{db: db}
	for _, c := range []struct {
		tenant   uint64
		source   string
		external string
		blocked  bool
	}{
		{7, "source", "external", true},
		{8, "source", "external", false},
		{7, "other", "external", false},
		{7, "source", "released", false},
	} {
		blocked, err := repo.IsAssetSourceSuppressed(context.Background(), c.tenant, c.source, c.external)
		require.NoError(t, err)
		require.Equal(t, c.blocked, blocked)
	}
	require.NoError(t, db.Exec(`DROP TABLE knowledge_sync_suppressions`).Error)
	_, err = repo.IsAssetSourceSuppressed(context.Background(), 7, "source", "external")
	require.Error(t, err)
}
