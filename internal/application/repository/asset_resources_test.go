package repository

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestAssetResourceDeletionTombstoneAndRetry(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "resources.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&types.StoredResource{}, &types.ResourceBinding{}))
	db, err = types.EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	resource := &types.StoredResource{
		ID: "resource", TenantID: 7, Handle: "stable", Provider: "local",
		PhysicalPath: "local://original", LocationHash: "location",
	}
	require.NoError(t, db.Create(resource).Error)
	repo := &resourceRepository{db: db}
	ctx := context.Background()
	require.NoError(t, db.Create(&types.ResourceBinding{
		ID: "hold", ResourceID: resource.ID, TenantID: 7, OwnerType: "knowledge_asset", OwnerID: "trash",
	}).Error)
	calls := 0
	remove := func(context.Context, string) error { calls++; return nil }
	handled, err := repo.DeleteAssetResource(ctx, "resource://stable", remove)
	require.True(t, handled)
	require.Error(t, err)
	require.Zero(t, calls)
	// Fixture setup only: production migration forbids deleting an asset hold.
	require.NoError(t, db.Exec(`DELETE FROM resource_bindings WHERE id='hold'`).Error)
	storageFailure := errors.New("synthetic storage failure")
	handled, err = repo.DeleteAssetResource(ctx, "local://original", func(_ context.Context, path string) error {
		calls++
		require.Equal(t, "local://original", path)
		var tombstone types.StoredResource
		require.NoError(t, db.Unscoped().First(&tombstone, "id=?", resource.ID).Error)
		require.Equal(t, types.ResourceStateDeleted, tombstone.State)
		require.True(t, tombstone.DeletedAt.Valid)
		return storageFailure
	})
	require.True(t, handled)
	require.ErrorIs(t, err, storageFailure)
	// The stable handle must support retry even though active lookups hide it.
	handled, err = repo.DeleteAssetResource(ctx, "resource://stable", remove)
	require.True(t, handled)
	require.NoError(t, err)
	require.Equal(t, 2, calls)
}
