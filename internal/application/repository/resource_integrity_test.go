package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func openResourceIntegrityTestDB(t *testing.T, withRetentionTrigger bool) (*gorm.DB, *resourceRepository) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "resource-integrity.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&types.StoredResource{}, &types.ResourceBinding{}))
	if withRetentionTrigger {
		require.NoError(t, db.Exec(`CREATE TRIGGER knowledge_asset_resource_update BEFORE UPDATE ON resources
 WHEN (NEW.deleted_at IS NOT NULL OR NEW.state<>'active' OR NEW.lifecycle<>'persistent' OR NEW.expires_at IS NOT NULL
 OR NEW.id IS NOT OLD.id OR NEW.tenant_id IS NOT OLD.tenant_id OR NEW.handle IS NOT OLD.handle
 OR NEW.storage_backend_id IS NOT OLD.storage_backend_id OR NEW.provider IS NOT OLD.provider
 OR NEW.physical_path IS NOT OLD.physical_path OR NEW.location_hash IS NOT OLD.location_hash
 OR NEW.content_hash IS NOT OLD.content_hash OR NEW.size IS NOT OLD.size)
 AND EXISTS(SELECT 1 FROM resource_bindings b WHERE b.resource_id=OLD.id AND b.owner_type='knowledge_asset')
 BEGIN SELECT RAISE(ABORT,'knowledge asset is retained'); END;`).Error)
	}
	return db, &resourceRepository{db: db}
}

func testSHA256(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

func seedLegacyResource(
	t *testing.T,
	db *gorm.DB,
	res *types.StoredResource,
	ownerType, ownerID, relation string,
) *types.StoredResource {
	t.Helper()
	require.NoError(t, db.Create(res).Error)
	if ownerType != "" {
		require.NoError(t, db.Create(&types.ResourceBinding{
			ResourceID: res.ID,
			TenantID:   res.TenantID,
			OwnerType:  ownerType,
			OwnerID:    ownerID,
			Relation:   relation,
		}).Error)
	}
	var reloaded types.StoredResource
	require.NoError(t, db.Where("id = ?", res.ID).First(&reloaded).Error)
	return &reloaded
}

func TestInitializeLegacyContentHashActiveEmptyHashAndNullBackend(t *testing.T) {
	db, repo := openResourceIntegrityTestDB(t, true)
	ctx := context.Background()

	// Case 1: size=0 and SQL NULL storage_backend_id (historical nullable column).
	res := seedLegacyResource(t, db, &types.StoredResource{
		ID:           "res-null-backend",
		Handle:       "AbCdEfGhIjKlMnOpQrStU1",
		TenantID:     7,
		Provider:     "local",
		PhysicalPath: "local://7/exports/legacy.png",
		LocationHash: testSHA256("local://7/exports/legacy.png"),
		Size:         0,
		ContentHash:  "",
		Lifecycle:    types.ResourceLifecyclePersistent,
		State:        types.ResourceStateActive,
	}, types.ResourceOwnerMessage, "msg-1", types.ResourceRelationAttachment)
	require.NoError(t, db.Exec(`UPDATE resources SET storage_backend_id = NULL WHERE id = ?`, res.ID).Error)
	var reloaded types.StoredResource
	require.NoError(t, db.Where("id = ?", res.ID).First(&reloaded).Error)

	wantHash := testSHA256("legacy-message-bytes")
	updated, err := repo.InitializeLegacyContentHash(ctx, interfaces.LegacyResourceHashInit{
		Expected:    &reloaded,
		OwnerType:   types.ResourceOwnerMessage,
		OwnerID:     "msg-1",
		ContentHash: wantHash,
		Size:        int64(len("legacy-message-bytes")),
	})
	require.NoError(t, err)
	require.True(t, updated)

	var after types.StoredResource
	require.NoError(t, db.Where("id = ?", res.ID).First(&after).Error)
	require.Equal(t, wantHash, after.ContentHash)
	require.EqualValues(t, len("legacy-message-bytes"), after.Size)

	// Case 2: non-zero recorded size and explicit storage_backend_id + future expires_at.
	future := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	tempRes := seedLegacyResource(t, db, &types.StoredResource{
		ID:               "res-temp-sized",
		Handle:           "AbCdEfGhIjKlMnOpQrStU2",
		TenantID:         7,
		StorageBackendID: "backend-legacy",
		Provider:         "local",
		PhysicalPath:     "storage://backend-legacy/local://7/temp/doc.md",
		LocationHash:     testSHA256("storage://backend-legacy/local://7/temp/doc.md"),
		Size:             11,
		ContentHash:      "",
		Lifecycle:        types.ResourceLifecycleTemporary,
		ExpiresAt:        &future,
		State:            types.ResourceStateActive,
	}, types.ResourceOwnerTemporaryDocument, "tmp-1", types.ResourceRelationAttachment)

	tempHash := testSHA256("hello world")
	updated, err = repo.InitializeLegacyContentHash(ctx, interfaces.LegacyResourceHashInit{
		Expected:    tempRes,
		OwnerType:   types.ResourceOwnerTemporaryDocument,
		OwnerID:     "tmp-1",
		ContentHash: tempHash,
		Size:        11,
	})
	require.NoError(t, err)
	require.True(t, updated)

	var afterTemp types.StoredResource
	require.NoError(t, db.Where("id = ?", tempRes.ID).First(&afterTemp).Error)
	require.Equal(t, tempHash, afterTemp.ContentHash)
	require.EqualValues(t, 11, afterTemp.Size)
}

func TestInitializeLegacyContentHashNeverOverwritesPopulatedHash(t *testing.T) {
	db, repo := openResourceIntegrityTestDB(t, true)
	ctx := context.Background()

	res := seedLegacyResource(t, db, &types.StoredResource{
		ID:           "res-populated",
		Handle:       "AbCdEfGhIjKlMnOpQrStU3",
		TenantID:     7,
		Provider:     "local",
		PhysicalPath: "local://7/exports/a.png",
		LocationHash: testSHA256("local://7/exports/a.png"),
		Size:         0,
		ContentHash:  "",
		Lifecycle:    types.ResourceLifecyclePersistent,
		State:        types.ResourceStateActive,
	}, types.ResourceOwnerMessage, "msg-1", types.ResourceRelationAttachment)

	hashA := testSHA256("payload-a")
	hashB := testSHA256("payload-b")

	// First writer populates the empty hash.
	updated, err := repo.InitializeLegacyContentHash(ctx, interfaces.LegacyResourceHashInit{
		Expected:    res,
		OwnerType:   types.ResourceOwnerMessage,
		OwnerID:     "msg-1",
		ContentHash: hashA,
		Size:        int64(len("payload-a")),
	})
	require.NoError(t, err)
	require.True(t, updated)

	// Matching concurrent loser (saw empty hash before) succeeds without overwriting.
	updated, err = repo.InitializeLegacyContentHash(ctx, interfaces.LegacyResourceHashInit{
		Expected:    res,
		OwnerType:   types.ResourceOwnerMessage,
		OwnerID:     "msg-1",
		ContentHash: hashA,
		Size:        int64(len("payload-a")),
	})
	require.NoError(t, err)
	require.False(t, updated)

	// Conflicting writer (different hash or different size) fails closed and never overwrites.
	updated, err = repo.InitializeLegacyContentHash(ctx, interfaces.LegacyResourceHashInit{
		Expected:    res,
		OwnerType:   types.ResourceOwnerMessage,
		OwnerID:     "msg-1",
		ContentHash: hashB,
		Size:        int64(len("payload-b")),
	})
	require.ErrorIs(t, err, ErrLegacyResourceHashConflict)
	require.False(t, updated)

	updated, err = repo.InitializeLegacyContentHash(ctx, interfaces.LegacyResourceHashInit{
		Expected:    res,
		OwnerType:   types.ResourceOwnerMessage,
		OwnerID:     "msg-1",
		ContentHash: hashA,
		Size:        999,
	})
	require.ErrorIs(t, err, ErrLegacyResourceHashConflict)
	require.False(t, updated)

	var after types.StoredResource
	require.NoError(t, db.Where("id = ?", res.ID).First(&after).Error)
	require.Equal(t, hashA, after.ContentHash)
	require.EqualValues(t, len("payload-a"), after.Size)
}

func TestInitializeLegacyContentHashExcludesKnowledgeAndRetainedAssets(t *testing.T) {
	for _, protectedType := range []string{types.ResourceOwnerKnowledge, resourceOwnerKnowledgeAsset} {
		t.Run(protectedType, func(t *testing.T) {
			db, repo := openResourceIntegrityTestDB(t, true)
			ctx := context.Background()

			res := seedLegacyResource(t, db, &types.StoredResource{
				ID:               "res-" + protectedType,
				Handle:           "AbCdEfGhIjKlMnOpQrStU4",
				TenantID:         7,
				StorageBackendID: "backend-1",
				Provider:         "local",
				PhysicalPath:     "storage://backend-1/local://7/exports/shared.png",
				LocationHash:     testSHA256("storage://backend-1/local://7/exports/shared.png"),
				Size:             0,
				ContentHash:      "",
				Lifecycle:        types.ResourceLifecyclePersistent,
				State:            types.ResourceStateActive,
			}, types.ResourceOwnerMessage, "msg-1", types.ResourceRelationAttachment)

			require.NoError(t, db.Create(&types.ResourceBinding{
				ResourceID: res.ID,
				TenantID:   res.TenantID,
				OwnerType:  protectedType,
				OwnerID:    "doc-1",
				Relation:   types.ResourceRelationSourceFile,
			}).Error)

			updated, err := repo.InitializeLegacyContentHash(ctx, interfaces.LegacyResourceHashInit{
				Expected:    res,
				OwnerType:   types.ResourceOwnerMessage,
				OwnerID:     "msg-1",
				ContentHash: testSHA256("protected-bytes"),
				Size:        15,
			})
			require.ErrorIs(t, err, ErrLegacyResourceHashConflict)
			require.False(t, updated)

			var after types.StoredResource
			require.NoError(t, db.Where("id = ?", res.ID).First(&after).Error)
			require.Empty(t, after.ContentHash, "protected resource must remain untouched")
			require.Zero(t, after.Size)
		})
	}
}

func TestInitializeLegacyContentHashRejectsDriftDeletedExpiredAndSizeMismatch(t *testing.T) {
	scenarios := []string{
		"deleted_state",
		"soft_deleted",
		"expired_resource",
		"expires_at_drifted_between_future_timestamps",
		"expires_at_cleared_to_null",
		"expires_at_added_from_null",
		"size_mismatch_input",
		"size_drifted_in_db",
		"backend_changed",
		"provider_changed",
		"path_changed",
		"owner_binding_removed",
		"dummy_provider",
		"invalid_hash",
	}

	for _, scenario := range scenarios {
		t.Run(scenario, func(t *testing.T) {
			db, repo := openResourceIntegrityTestDB(t, true)
			ctx := context.Background()

			initialSize := int64(0)
			if scenario == "size_mismatch_input" {
				initialSize = 10
			}
			provider := "local"
			if scenario == "dummy_provider" {
				provider = "dummy"
			}
			var initialExpires *time.Time
			if scenario == "expires_at_drifted_between_future_timestamps" ||
				scenario == "expires_at_cleared_to_null" {
				exp := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
				initialExpires = &exp
			}
			res := seedLegacyResource(t, db, &types.StoredResource{
				ID:               "res-" + scenario,
				Handle:           "AbCdEfGhIjKlMnOpQrStU5",
				TenantID:         7,
				StorageBackendID: "backend-1",
				Provider:         provider,
				PhysicalPath:     "storage://backend-1/" + provider + "://7/exports/file.bin",
				LocationHash:     testSHA256("storage://backend-1/" + provider + "://7/exports/file.bin"),
				Size:             initialSize,
				ContentHash:      "",
				Lifecycle:        types.ResourceLifecyclePersistent,
				ExpiresAt:        initialExpires,
				State:            types.ResourceStateActive,
			}, types.ResourceOwnerMessage, "msg-1", types.ResourceRelationAttachment)

			init := interfaces.LegacyResourceHashInit{
				Expected:    res,
				OwnerType:   types.ResourceOwnerMessage,
				OwnerID:     "msg-1",
				ContentHash: testSHA256("file-bytes"),
				Size:        10,
			}

			switch scenario {
			case "deleted_state":
				require.NoError(t, db.Exec(`UPDATE resources SET state=? WHERE id=?`,
					types.ResourceStateDeleted, res.ID).Error)
			case "soft_deleted":
				require.NoError(t, db.Exec(`UPDATE resources SET deleted_at=CURRENT_TIMESTAMP WHERE id=?`,
					res.ID).Error)
			case "expired_resource":
				require.NoError(t, db.Exec(`UPDATE resources SET expires_at=? WHERE id=?`,
					time.Now().UTC().Add(-time.Minute), res.ID).Error)
			case "expires_at_drifted_between_future_timestamps":
				later := initialExpires.Add(2 * time.Hour)
				require.NoError(t, db.Exec(`UPDATE resources SET expires_at=? WHERE id=?`,
					later, res.ID).Error)
			case "expires_at_cleared_to_null":
				require.NoError(t, db.Exec(`UPDATE resources SET expires_at=NULL WHERE id=?`,
					res.ID).Error)
			case "expires_at_added_from_null":
				future := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
				require.NoError(t, db.Exec(`UPDATE resources SET expires_at=? WHERE id=?`,
					future, res.ID).Error)
			case "size_mismatch_input":
				init.Size = 99
			case "size_drifted_in_db":
				require.NoError(t, db.Exec(`UPDATE resources SET size=42 WHERE id=?`, res.ID).Error)
			case "backend_changed":
				require.NoError(t, db.Exec(`UPDATE resources SET storage_backend_id='backend-2' WHERE id=?`,
					res.ID).Error)
			case "provider_changed":
				require.NoError(t, db.Exec(`UPDATE resources SET provider='s3' WHERE id=?`, res.ID).Error)
			case "path_changed":
				require.NoError(t, db.Exec(
					`UPDATE resources SET physical_path='storage://backend-1/local://7/other.bin' WHERE id=?`,
					res.ID,
				).Error)
			case "owner_binding_removed":
				require.NoError(t, db.Exec(`DELETE FROM resource_bindings WHERE resource_id=?`, res.ID).Error)
			case "invalid_hash":
				init.ContentHash = "not-a-sha256"
			}

			updated, err := repo.InitializeLegacyContentHash(ctx, init)
			require.ErrorIs(t, err, ErrLegacyResourceHashConflict)
			require.False(t, updated)

			var after types.StoredResource
			require.NoError(t, db.Unscoped().Where("id = ?", res.ID).First(&after).Error)
			require.Empty(t, after.ContentHash)
		})
	}
}

func TestInitializeLegacyContentHashConcurrentCAS(t *testing.T) {
	db, repo := openResourceIntegrityTestDB(t, true)
	// Serialize SQLite access via single connection + busy timeout for deterministic concurrent CAS test.
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	ctx := context.Background()

	res := seedLegacyResource(t, db, &types.StoredResource{
		ID:               "res-concurrent",
		Handle:           "AbCdEfGhIjKlMnOpQrStU6",
		TenantID:         7,
		StorageBackendID: "backend-1",
		Provider:         "local",
		PhysicalPath:     "storage://backend-1/local://7/exports/race.bin",
		LocationHash:     testSHA256("storage://backend-1/local://7/exports/race.bin"),
		Size:             0,
		ContentHash:      "",
		Lifecycle:        types.ResourceLifecyclePersistent,
		State:            types.ResourceStateActive,
	}, types.ResourceOwnerMessage, "msg-race", types.ResourceRelationAttachment)

	wantHash := testSHA256("identical-concurrent-bytes")
	wantSize := int64(len("identical-concurrent-bytes"))

	const workers = 4
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]bool, workers)
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			copyRes := *res
			results[idx], errs[idx] = repo.InitializeLegacyContentHash(ctx, interfaces.LegacyResourceHashInit{
				Expected:    &copyRes,
				OwnerType:   types.ResourceOwnerMessage,
				OwnerID:     "msg-race",
				ContentHash: wantHash,
				Size:        wantSize,
			})
		}(i)
	}
	close(start)
	wg.Wait()

	winners := 0
	for i := 0; i < workers; i++ {
		require.NoError(t, errs[i])
		if results[i] {
			winners++
		}
	}
	require.Equal(t, 1, winners, "exactly one concurrent caller must win the CAS update")

	var after types.StoredResource
	require.NoError(t, db.Where("id = ?", res.ID).First(&after).Error)
	require.Equal(t, wantHash, after.ContentHash)
	require.Equal(t, wantSize, after.Size)
}
