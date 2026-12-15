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

func TestAssetAnonymousLegacyLinksCannotReadRegisteredOrOriginalFiles(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "anonymous.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&types.StoredResource{}, &types.Knowledge{}))
	db, err = types.EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	resource := &types.StoredResource{
		ID: "registered", TenantID: 7, Handle: "stable", Provider: "local",
		StorageBackendID: "backend", PhysicalPath: "storage://backend/local://7/original.png", LocationHash: "location",
	}
	require.NoError(t, db.Create(resource).Error)
	require.NoError(t, db.Exec(`INSERT INTO knowledges
(id,tenant_id,knowledge_base_id,file_path,metadata,custom_metadata)
VALUES('legacy',7,'kb','local://7/legacy.pdf','{}','{}')`).Error)
	repo := &tenantRepository{db: db}
	ctx := context.Background()
	for _, path := range []string{
		resource.ID, "resource://stable", resource.PhysicalPath,
		"local://7/original.png", "local://7/legacy.pdf",
	} {
		require.ErrorIs(t, repo.CheckAnonymousFileRead(ctx, 7, path), types.ErrAssetNotVisible, path)
	}
	require.NoError(t, repo.CheckAnonymousFileRead(ctx, 7, "local://7/legacy-rendering.png"))
	// The tombstone is deliberately queried too: a stale HMAC cannot outlive it.
	require.NoError(t, db.Model(resource).Update("state", types.ResourceStateDeleted).Error)
	require.ErrorIs(t, repo.CheckAnonymousFileRead(ctx, 7, resource.PhysicalPath), types.ErrAssetNotVisible)
	require.NoError(t, db.Exec(`UPDATE knowledges SET deleted_at=CURRENT_TIMESTAMP WHERE id='legacy'`).Error)
	require.ErrorIs(t, repo.CheckAnonymousFileRead(ctx, 7, "local://7/legacy.pdf"), types.ErrAssetNotVisible)
}
