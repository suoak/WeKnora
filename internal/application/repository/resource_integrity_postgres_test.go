package repository

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const resourceIntegrityPostgresDSNEnv = "KNOWHUB_ASSET_JOURNAL_TEST_DSN"

func readVersionedMigrationSQL(t *testing.T, filename string) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for range 6 {
		candidate := filepath.Join(dir, "migrations", "versioned", filename)
		if data, readErr := os.ReadFile(candidate); readErr == nil {
			return string(data)
		}
		dir = filepath.Dir(dir)
	}
	t.Fatalf("versioned migration %s not found", filename)
	return ""
}

// openResourceIntegrityPostgresTestDB opens an isolated synthetic schema inside
// the coordinator-supplied disposable PostgreSQL database and applies the
// versioned resource registry (000069) plus retention guard (003069) DDL.
//
// Scope note: full application migrations are intentionally not applied here;
// only minimal stub tables for knowledges/chunks (needed solely so the sibling
// triggers in 003069 attach cleanly without editing the versioned SQL) plus the
// unmodified 000069 and 003069 migration files are loaded into the per-test
// schema. Cleanup drops only that synthetic schema.
func openResourceIntegrityPostgresTestDB(t *testing.T) (*gorm.DB, *resourceRepository) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv(resourceIntegrityPostgresDSNEnv))
	if dsn == "" {
		t.Skipf("%s is not set; skipping real PostgreSQL H2 repository tests",
			resourceIntegrityPostgresDSNEnv)
	}
	parsed, err := url.Parse(dsn)
	require.NoError(t, err)
	require.Contains(t, parsed.Scheme, "postgres", "PostgreSQL DSN required")
	require.Equal(t, "/asset_journal_test", parsed.Path,
		"dedicated disposable asset_journal_test database required")

	gormCfg := &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)}
	admin, err := gorm.Open(postgres.Open(dsn), gormCfg)
	require.NoError(t, err)
	adminSQL, err := admin.DB()
	require.NoError(t, err)

	schema := "resource_integrity_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	setupCtx, cancelSetup := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelSetup()
	require.NoError(t, admin.WithContext(setupCtx).Exec("CREATE SCHEMA "+schema).Error)

	// Register schema drop first so LIFO cleanup closes the test pool before
	// dropping the isolated synthetic schema.
	t.Cleanup(func() {
		dropCtx, cancelDrop := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancelDrop()
		require.NoError(t, admin.WithContext(dropCtx).Exec("DROP SCHEMA "+schema+" CASCADE").Error)
		require.NoError(t, adminSQL.Close())
	})

	scopedURL := *parsed
	query := scopedURL.Query()
	query.Set("search_path", schema)
	query.Set("TimeZone", "UTC")
	scopedURL.RawQuery = query.Encode()

	db, err := gorm.Open(postgres.Open(scopedURL.String()), gormCfg)
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(16)
	sqlDB.SetMaxIdleConns(8)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })

	var currentSchema string
	require.NoError(t, db.WithContext(setupCtx).Raw("SELECT current_schema()").Scan(&currentSchema).Error)
	require.Equal(t, schema, currentSchema, "connections must stay isolated to synthetic schema")

	// Minimal parent tables required only so unmodified 003069 trigger DDL
	// attaches cleanly inside this synthetic schema.
	require.NoError(t, db.WithContext(setupCtx).Exec(`
CREATE TABLE knowledges (
    id VARCHAR(36) PRIMARY KEY,
    tenant_id BIGINT NOT NULL,
    metadata TEXT NOT NULL DEFAULT '{}',
    deleted_at TIMESTAMP NULL
);
CREATE TABLE chunks (
    id VARCHAR(36) PRIMARY KEY,
    tenant_id BIGINT NOT NULL,
    knowledge_id VARCHAR(36) NOT NULL
);`).Error)

	require.NoError(t, db.WithContext(setupCtx).Exec(
		readVersionedMigrationSQL(t, "000069_resource_registry.up.sql"),
	).Error)
	require.NoError(t, db.WithContext(setupCtx).Exec(
		readVersionedMigrationSQL(t, "003069_knowledge_asset_retention.up.sql"),
	).Error)

	var guardCount int64
	require.NoError(t, db.WithContext(setupCtx).Raw(`SELECT COUNT(*)
FROM pg_catalog.pg_trigger tg
JOIN pg_catalog.pg_class cls ON cls.oid = tg.tgrelid
JOIN pg_catalog.pg_namespace ns ON ns.oid = cls.relnamespace
WHERE ns.nspname = ?
  AND cls.relname = 'resources'
  AND tg.tgname = 'knowledge_asset_resource_guard'
  AND NOT tg.tgisinternal
  AND tg.tgenabled <> 'D'`, schema).Scan(&guardCount).Error)
	require.EqualValues(t, 1, guardCount,
		"real versioned 003069 knowledge_asset_resource_guard trigger must be active")

	return db, &resourceRepository{db: db}
}

func seedPostgresLegacyResource(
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

func cloneStoredResource(src *types.StoredResource) *types.StoredResource {
	cp := *src
	if src.ExpiresAt != nil {
		tCopy := *src.ExpiresAt
		cp.ExpiresAt = &tCopy
	}
	return &cp
}

func TestInitializeLegacyContentHashConcurrentCASPostgres(t *testing.T) {
	db, repo := openResourceIntegrityPostgresTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	t.Run("single_and_matching_concurrent_winners", func(t *testing.T) {
		res := seedPostgresLegacyResource(t, db.WithContext(ctx), &types.StoredResource{
			ID:               "pg-cas-matching",
			Handle:           "PgCasMatchHandle000001",
			TenantID:         7,
			StorageBackendID: "backend-1",
			Provider:         "local",
			PhysicalPath:     "storage://backend-1/local://7/exports/pg-match.bin",
			LocationHash:     testSHA256("storage://backend-1/local://7/exports/pg-match.bin"),
			Size:             0,
			ContentHash:      "",
			Lifecycle:        types.ResourceLifecyclePersistent,
			State:            types.ResourceStateActive,
		}, types.ResourceOwnerMessage, "msg-pg-match", types.ResourceRelationAttachment)

		wantHash := testSHA256("identical-pg-payload")
		wantSize := int64(len("identical-pg-payload"))

		const workers = 6
		start := make(chan struct{})
		results := make([]bool, workers)
		errs := make([]error, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				results[idx], errs[idx] = repo.InitializeLegacyContentHash(
					ctx,
					interfaces.LegacyResourceHashInit{
						Expected:    cloneStoredResource(res),
						OwnerType:   types.ResourceOwnerMessage,
						OwnerID:     "msg-pg-match",
						ContentHash: wantHash,
						Size:        wantSize,
					},
				)
			}(i)
		}
		close(start)
		wg.Wait()

		winners := 0
		for i := range workers {
			require.NoError(t, errs[i])
			if results[i] {
				winners++
			}
		}
		require.Equal(t, 1, winners, "exactly one concurrent caller must win the CAS write")

		var after types.StoredResource
		require.NoError(t, db.WithContext(ctx).Where("id = ?", res.ID).First(&after).Error)
		require.Equal(t, wantHash, after.ContentHash)
		require.Equal(t, wantSize, after.Size)
	})

	t.Run("conflicting_concurrent_writers", func(t *testing.T) {
		res := seedPostgresLegacyResource(t, db.WithContext(ctx), &types.StoredResource{
			ID:               "pg-cas-conflict",
			Handle:           "PgCasConflHandle000002",
			TenantID:         7,
			StorageBackendID: "backend-1",
			Provider:         "local",
			PhysicalPath:     "storage://backend-1/local://7/exports/pg-conflict.bin",
			LocationHash:     testSHA256("storage://backend-1/local://7/exports/pg-conflict.bin"),
			Size:             0,
			ContentHash:      "",
			Lifecycle:        types.ResourceLifecyclePersistent,
			State:            types.ResourceStateActive,
		}, types.ResourceOwnerMessage, "msg-pg-conflict", types.ResourceRelationAttachment)

		hashA := testSHA256("candidate-payload-alpha")
		sizeA := int64(len("candidate-payload-alpha"))
		hashB := testSHA256("candidate-payload-beta-different")
		sizeB := int64(len("candidate-payload-beta-different"))

		type attempt struct {
			hash    string
			size    int64
			updated bool
			err     error
		}
		attempts := []attempt{
			{hash: hashA, size: sizeA},
			{hash: hashA, size: sizeA},
			{hash: hashB, size: sizeB},
			{hash: hashB, size: sizeB},
			{hash: hashA, size: sizeA + 99},
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range attempts {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				attempts[idx].updated, attempts[idx].err = repo.InitializeLegacyContentHash(
					ctx,
					interfaces.LegacyResourceHashInit{
						Expected:    cloneStoredResource(res),
						OwnerType:   types.ResourceOwnerMessage,
						OwnerID:     "msg-pg-conflict",
						ContentHash: attempts[idx].hash,
						Size:        attempts[idx].size,
					},
				)
			}(i)
		}
		close(start)
		wg.Wait()

		var after types.StoredResource
		require.NoError(t, db.WithContext(ctx).Where("id = ?", res.ID).First(&after).Error)
		require.NotEmpty(t, after.ContentHash)

		winners := 0
		conflicts := 0
		for _, a := range attempts {
			if a.updated {
				winners++
				require.NoError(t, a.err)
				require.Equal(t, after.ContentHash, a.hash)
				require.Equal(t, after.Size, a.size)
				continue
			}
			if a.hash == after.ContentHash && a.size == after.Size {
				require.NoError(t, a.err)
			} else {
				require.ErrorIs(t, a.err, ErrLegacyResourceHashConflict)
				conflicts++
			}
		}
		require.Equal(t, 1, winners, "exactly one candidate must win the race")
		require.GreaterOrEqual(t, conflicts, 3, "every mismatched candidate must fail closed")

		// A subsequent conflicting attempt after population must also fail without overwriting.
		updated, err := repo.InitializeLegacyContentHash(ctx, interfaces.LegacyResourceHashInit{
			Expected:    cloneStoredResource(res),
			OwnerType:   types.ResourceOwnerMessage,
			OwnerID:     "msg-pg-conflict",
			ContentHash: testSHA256("post-winner-overwrite-attempt"),
			Size:        42,
		})
		require.ErrorIs(t, err, ErrLegacyResourceHashConflict)
		require.False(t, updated)

		var final types.StoredResource
		require.NoError(t, db.WithContext(ctx).Where("id = ?", res.ID).First(&final).Error)
		require.Equal(t, after.ContentHash, final.ContentHash)
		require.Equal(t, after.Size, final.Size)
	})
}

func TestInitializeLegacyContentHashNullBackendPostgres(t *testing.T) {
	db, repo := openResourceIntegrityPostgresTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	t.Run("sql_null_backend_matches_empty_expected", func(t *testing.T) {
		res := seedPostgresLegacyResource(t, db.WithContext(ctx), &types.StoredResource{
			ID:           "pg-null-backend-ok",
			Handle:       "PgNullBackendOk0000001",
			TenantID:     7,
			Provider:     "local",
			PhysicalPath: "local://7/exports/pg-null-backend.png",
			LocationHash: testSHA256("local://7/exports/pg-null-backend.png"),
			Size:         0,
			ContentHash:  "",
			Lifecycle:    types.ResourceLifecyclePersistent,
			State:        types.ResourceStateActive,
		}, types.ResourceOwnerMessage, "msg-null-ok", types.ResourceRelationAttachment)

		require.NoError(t, db.WithContext(ctx).Exec(
			"UPDATE resources SET storage_backend_id = NULL WHERE id = ?", res.ID,
		).Error)
		var isNull bool
		require.NoError(t, db.WithContext(ctx).Raw(
			"SELECT storage_backend_id IS NULL FROM resources WHERE id = ?", res.ID,
		).Scan(&isNull).Error)
		require.True(t, isNull, "precondition: storage_backend_id must be SQL NULL")

		var reloaded types.StoredResource
		require.NoError(t, db.WithContext(ctx).Where("id = ?", res.ID).First(&reloaded).Error)
		require.Empty(t, reloaded.StorageBackendID)

		wantHash := testSHA256("null-backend-bytes")
		wantSize := int64(len("null-backend-bytes"))
		updated, err := repo.InitializeLegacyContentHash(ctx, interfaces.LegacyResourceHashInit{
			Expected:    &reloaded,
			OwnerType:   types.ResourceOwnerMessage,
			OwnerID:     "msg-null-ok",
			ContentHash: wantHash,
			Size:        wantSize,
		})
		require.NoError(t, err)
		require.True(t, updated)

		// Matching concurrent loser against the same NULL backend must return (false, nil).
		updated, err = repo.InitializeLegacyContentHash(ctx, interfaces.LegacyResourceHashInit{
			Expected:    &reloaded,
			OwnerType:   types.ResourceOwnerMessage,
			OwnerID:     "msg-null-ok",
			ContentHash: wantHash,
			Size:        wantSize,
		})
		require.NoError(t, err)
		require.False(t, updated)

		var after types.StoredResource
		require.NoError(t, db.WithContext(ctx).Where("id = ?", res.ID).First(&after).Error)
		require.Equal(t, wantHash, after.ContentHash)
		require.Equal(t, wantSize, after.Size)
		require.NoError(t, db.WithContext(ctx).Raw(
			"SELECT storage_backend_id IS NULL FROM resources WHERE id = ?", res.ID,
		).Scan(&isNull).Error)
		require.True(t, isNull, "CAS must not alter SQL NULL storage_backend_id")
	})

	t.Run("null_to_non_null_backend_drift_rejected", func(t *testing.T) {
		res := seedPostgresLegacyResource(t, db.WithContext(ctx), &types.StoredResource{
			ID:           "pg-null-backend-drift",
			Handle:       "PgNullBackendDrft00002",
			TenantID:     7,
			Provider:     "local",
			PhysicalPath: "local://7/exports/pg-null-drift.png",
			LocationHash: testSHA256("local://7/exports/pg-null-drift.png"),
			Size:         0,
			ContentHash:  "",
			Lifecycle:    types.ResourceLifecyclePersistent,
			State:        types.ResourceStateActive,
		}, types.ResourceOwnerMessage, "msg-null-drift", types.ResourceRelationAttachment)

		require.NoError(t, db.WithContext(ctx).Exec(
			"UPDATE resources SET storage_backend_id = NULL WHERE id = ?", res.ID,
		).Error)
		var expected types.StoredResource
		require.NoError(t, db.WithContext(ctx).Where("id = ?", res.ID).First(&expected).Error)

		require.NoError(t, db.WithContext(ctx).Exec(
			"UPDATE resources SET storage_backend_id = 'backend-new' WHERE id = ?", res.ID,
		).Error)

		updated, err := repo.InitializeLegacyContentHash(ctx, interfaces.LegacyResourceHashInit{
			Expected:    &expected,
			OwnerType:   types.ResourceOwnerMessage,
			OwnerID:     "msg-null-drift",
			ContentHash: testSHA256("drift-bytes"),
			Size:        11,
		})
		require.ErrorIs(t, err, ErrLegacyResourceHashConflict)
		require.False(t, updated)

		var after types.StoredResource
		require.NoError(t, db.WithContext(ctx).Where("id = ?", res.ID).First(&after).Error)
		require.Empty(t, after.ContentHash)
	})

	t.Run("non_null_to_null_backend_drift_rejected", func(t *testing.T) {
		res := seedPostgresLegacyResource(t, db.WithContext(ctx), &types.StoredResource{
			ID:               "pg-non-null-to-null",
			Handle:           "PgNonNullToNull0000003",
			TenantID:         7,
			StorageBackendID: "backend-legacy",
			Provider:         "local",
			PhysicalPath:     "storage://backend-legacy/local://7/exports/pg-nonnull-drift.png",
			LocationHash:     testSHA256("storage://backend-legacy/local://7/exports/pg-nonnull-drift.png"),
			Size:             0,
			ContentHash:      "",
			Lifecycle:        types.ResourceLifecyclePersistent,
			State:            types.ResourceStateActive,
		}, types.ResourceOwnerMessage, "msg-nonnull-drift", types.ResourceRelationAttachment)

		require.NoError(t, db.WithContext(ctx).Exec(
			"UPDATE resources SET storage_backend_id = NULL WHERE id = ?", res.ID,
		).Error)

		updated, err := repo.InitializeLegacyContentHash(ctx, interfaces.LegacyResourceHashInit{
			Expected:    res,
			OwnerType:   types.ResourceOwnerMessage,
			OwnerID:     "msg-nonnull-drift",
			ContentHash: testSHA256("nonnull-drift-bytes"),
			Size:        19,
		})
		require.ErrorIs(t, err, ErrLegacyResourceHashConflict)
		require.False(t, updated)

		var after types.StoredResource
		require.NoError(t, db.WithContext(ctx).Where("id = ?", res.ID).First(&after).Error)
		require.Empty(t, after.ContentHash)
	})
}

func TestInitializeLegacyContentHashExactFutureExpiryDriftPostgres(t *testing.T) {
	db, repo := openResourceIntegrityPostgresTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	t.Run("exact_future_expiry_succeeds", func(t *testing.T) {
		future := time.Now().UTC().Add(30 * time.Minute).Truncate(time.Microsecond)
		res := seedPostgresLegacyResource(t, db.WithContext(ctx), &types.StoredResource{
			ID:               "pg-expiry-exact",
			Handle:           "PgExpiryExact000000001",
			TenantID:         7,
			StorageBackendID: "backend-1",
			Provider:         "local",
			PhysicalPath:     "storage://backend-1/local://7/temp/exact.md",
			LocationHash:     testSHA256("storage://backend-1/local://7/temp/exact.md"),
			Size:             0,
			ContentHash:      "",
			Lifecycle:        types.ResourceLifecycleTemporary,
			ExpiresAt:        &future,
			State:            types.ResourceStateActive,
		}, types.ResourceOwnerTemporaryDocument, "tmp-exact", types.ResourceRelationAttachment)

		wantHash := testSHA256("exact-expiry-body")
		wantSize := int64(len("exact-expiry-body"))
		updated, err := repo.InitializeLegacyContentHash(ctx, interfaces.LegacyResourceHashInit{
			Expected:    res,
			OwnerType:   types.ResourceOwnerTemporaryDocument,
			OwnerID:     "tmp-exact",
			ContentHash: wantHash,
			Size:        wantSize,
		})
		require.NoError(t, err)
		require.True(t, updated)

		var after types.StoredResource
		require.NoError(t, db.WithContext(ctx).Where("id = ?", res.ID).First(&after).Error)
		require.Equal(t, wantHash, after.ContentHash)
		require.Equal(t, wantSize, after.Size)
	})

	driftCases := []struct {
		name   string
		mutate func(t *testing.T, id string, orig *time.Time)
	}{
		{
			name: "future_to_later_future",
			mutate: func(t *testing.T, id string, orig *time.Time) {
				later := orig.Add(15 * time.Minute)
				require.NoError(t, db.WithContext(ctx).Exec(
					"UPDATE resources SET expires_at = ? WHERE id = ?", later, id,
				).Error)
			},
		},
		{
			name: "future_to_subsecond_future_drift",
			mutate: func(t *testing.T, id string, orig *time.Time) {
				shifted := orig.Add(10 * time.Millisecond)
				require.NoError(t, db.WithContext(ctx).Exec(
					"UPDATE resources SET expires_at = ? WHERE id = ?", shifted, id,
				).Error)
			},
		},
		{
			name: "future_cleared_to_null",
			mutate: func(t *testing.T, id string, _ *time.Time) {
				require.NoError(t, db.WithContext(ctx).Exec(
					"UPDATE resources SET expires_at = NULL WHERE id = ?", id,
				).Error)
			},
		},
		{
			name: "null_changed_to_future",
			mutate: func(t *testing.T, id string, _ *time.Time) {
				added := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
				require.NoError(t, db.WithContext(ctx).Exec(
					"UPDATE resources SET expires_at = ? WHERE id = ?", added, id,
				).Error)
			},
		},
	}

	for idx, tc := range driftCases {
		t.Run(tc.name, func(t *testing.T) {
			var initialExpires *time.Time
			if tc.name != "null_changed_to_future" {
				exp := time.Now().UTC().Add(30 * time.Minute).Truncate(time.Microsecond)
				initialExpires = &exp
			}
			handle := fmt.Sprintf("PgExpiryDrift%09d", idx+1)
			resID := fmt.Sprintf("pg-expiry-drift-%d", idx+1)
			ownerID := fmt.Sprintf("tmp-expiry-drift-%d", idx+1)
			res := seedPostgresLegacyResource(t, db.WithContext(ctx), &types.StoredResource{
				ID:               resID,
				Handle:           handle,
				TenantID:         7,
				StorageBackendID: "backend-1",
				Provider:         "local",
				PhysicalPath:     "storage://backend-1/local://7/temp/" + tc.name + ".md",
				LocationHash:     testSHA256("storage://backend-1/local://7/temp/" + tc.name + ".md"),
				Size:             0,
				ContentHash:      "",
				Lifecycle:        types.ResourceLifecycleTemporary,
				ExpiresAt:        initialExpires,
				State:            types.ResourceStateActive,
			}, types.ResourceOwnerTemporaryDocument, ownerID, types.ResourceRelationAttachment)

			tc.mutate(t, res.ID, res.ExpiresAt)

			updated, err := repo.InitializeLegacyContentHash(ctx, interfaces.LegacyResourceHashInit{
				Expected:    res,
				OwnerType:   types.ResourceOwnerTemporaryDocument,
				OwnerID:     ownerID,
				ContentHash: testSHA256("drifted-expiry-body"),
				Size:        19,
			})
			require.ErrorIs(t, err, ErrLegacyResourceHashConflict)
			require.False(t, updated)

			var after types.StoredResource
			require.NoError(t, db.WithContext(ctx).Where("id = ?", res.ID).First(&after).Error)
			require.Empty(t, after.ContentHash)
			require.Zero(t, after.Size)
		})
	}
}

func TestInitializeLegacyContentHashProtectedExclusionAnd003069GuardPostgres(t *testing.T) {
	db, repo := openResourceIntegrityPostgresTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	t.Run("knowledge_owner_excluded", func(t *testing.T) {
		res := seedPostgresLegacyResource(t, db.WithContext(ctx), &types.StoredResource{
			ID:               "pg-protected-knowledge",
			Handle:           "PgProtKnowledge0000001",
			TenantID:         7,
			StorageBackendID: "backend-1",
			Provider:         "local",
			PhysicalPath:     "storage://backend-1/local://7/exports/shared-doc.png",
			LocationHash:     testSHA256("storage://backend-1/local://7/exports/shared-doc.png"),
			Size:             0,
			ContentHash:      "",
			Lifecycle:        types.ResourceLifecyclePersistent,
			State:            types.ResourceStateActive,
		}, types.ResourceOwnerMessage, "msg-shared-doc", types.ResourceRelationAttachment)

		require.NoError(t, db.WithContext(ctx).Create(&types.ResourceBinding{
			ResourceID: res.ID,
			TenantID:   res.TenantID,
			OwnerType:  types.ResourceOwnerKnowledge,
			OwnerID:    "doc-1",
			Relation:   types.ResourceRelationSourceFile,
		}).Error)

		updated, err := repo.InitializeLegacyContentHash(ctx, interfaces.LegacyResourceHashInit{
			Expected:    res,
			OwnerType:   types.ResourceOwnerMessage,
			OwnerID:     "msg-shared-doc",
			ContentHash: testSHA256("should-not-write"),
			Size:        16,
		})
		require.ErrorIs(t, err, ErrLegacyResourceHashConflict)
		require.False(t, updated)

		var after types.StoredResource
		require.NoError(t, db.WithContext(ctx).Where("id = ?", res.ID).First(&after).Error)
		require.Empty(t, after.ContentHash)
		require.Zero(t, after.Size)
	})

	t.Run("knowledge_asset_excluded_and_003069_trigger_enforces_retention", func(t *testing.T) {
		res := seedPostgresLegacyResource(t, db.WithContext(ctx), &types.StoredResource{
			ID:               "pg-protected-asset",
			Handle:           "PgProtAsset00000000002",
			TenantID:         7,
			StorageBackendID: "backend-1",
			Provider:         "local",
			PhysicalPath:     "storage://backend-1/local://7/exports/retained.png",
			LocationHash:     testSHA256("storage://backend-1/local://7/exports/retained.png"),
			Size:             0,
			ContentHash:      "",
			Lifecycle:        types.ResourceLifecyclePersistent,
			State:            types.ResourceStateActive,
		}, types.ResourceOwnerMessage, "msg-retained", types.ResourceRelationAttachment)

		require.NoError(t, db.WithContext(ctx).Create(&types.ResourceBinding{
			ResourceID: res.ID,
			TenantID:   res.TenantID,
			OwnerType:  resourceOwnerKnowledgeAsset,
			OwnerID:    "active:doc-retained",
			Relation:   "retention",
		}).Error)

		// 1. Repository CAS cleanly excludes knowledge_asset rows without attempting mutation.
		updated, err := repo.InitializeLegacyContentHash(ctx, interfaces.LegacyResourceHashInit{
			Expected:    res,
			OwnerType:   types.ResourceOwnerMessage,
			OwnerID:     "msg-retained",
			ContentHash: testSHA256("retained-bytes"),
			Size:        14,
		})
		require.ErrorIs(t, err, ErrLegacyResourceHashConflict)
		require.False(t, updated)

		// 2. Prove the real versioned 003069 trigger actively blocks direct UPDATE
		// and DELETE on the retained resource row in PostgreSQL.
		rawUpdateErr := db.WithContext(ctx).Exec(
			"UPDATE resources SET content_hash = ?, size = ? WHERE id = ?",
			testSHA256("bypass-attempt"), 14, res.ID,
		).Error
		require.Error(t, rawUpdateErr)
		require.Contains(t, rawUpdateErr.Error(), "knowledge asset resource is retained")

		rawDeleteErr := db.WithContext(ctx).Exec(
			"DELETE FROM resources WHERE id = ?", res.ID,
		).Error
		require.Error(t, rawDeleteErr)
		require.Contains(t, rawDeleteErr.Error(), "knowledge asset resource is retained")

		var after types.StoredResource
		require.NoError(t, db.WithContext(ctx).Where("id = ?", res.ID).First(&after).Error)
		require.Empty(t, after.ContentHash)
		require.Zero(t, after.Size)
	})

	t.Run("non_retained_message_resource_passes_under_003069_trigger", func(t *testing.T) {
		res := seedPostgresLegacyResource(t, db.WithContext(ctx), &types.StoredResource{
			ID:               "pg-unretained-msg",
			Handle:           "PgUnretainedMsg0000003",
			TenantID:         7,
			StorageBackendID: "backend-1",
			Provider:         "local",
			PhysicalPath:     "storage://backend-1/local://7/exports/normal-msg.png",
			LocationHash:     testSHA256("storage://backend-1/local://7/exports/normal-msg.png"),
			Size:             0,
			ContentHash:      "",
			Lifecycle:        types.ResourceLifecyclePersistent,
			State:            types.ResourceStateActive,
		}, types.ResourceOwnerMessage, "msg-normal", types.ResourceRelationAttachment)

		wantHash := testSHA256("normal-msg-bytes")
		wantSize := int64(len("normal-msg-bytes"))
		updated, err := repo.InitializeLegacyContentHash(ctx, interfaces.LegacyResourceHashInit{
			Expected:    res,
			OwnerType:   types.ResourceOwnerMessage,
			OwnerID:     "msg-normal",
			ContentHash: wantHash,
			Size:        wantSize,
		})
		require.NoError(t, err)
		require.True(t, updated)

		var after types.StoredResource
		require.NoError(t, db.WithContext(ctx).Where("id = ?", res.ID).First(&after).Error)
		require.Equal(t, wantHash, after.ContentHash)
		require.Equal(t, wantSize, after.Size)
	})
}

// TestInitializeLegacyContentHashRowLockExpiryWaitPostgres verifies e7d289b2d:
// when a second connection holds the exact resource row lock across expires_at,
// InitializeLegacyContentHash must actually enter its transaction and block on
// the row lock BEFORE expiry, then after the lock is released past expiry,
// recheck post-lock time and reject the write without mutating the row.
func TestInitializeLegacyContentHashRowLockExpiryWaitPostgres(t *testing.T) {
	db, repo := openResourceIntegrityPostgresTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	expiresAt := time.Now().UTC().Add(2 * time.Second).Truncate(time.Microsecond)
	res := seedPostgresLegacyResource(t, db.WithContext(ctx), &types.StoredResource{
		ID:               "pg-row-lock-expiry",
		Handle:           "PgRowLockExpiry0000001",
		TenantID:         7,
		StorageBackendID: "backend-1",
		Provider:         "local",
		PhysicalPath:     "storage://backend-1/local://7/temp/lock-expiry.bin",
		LocationHash:     testSHA256("storage://backend-1/local://7/temp/lock-expiry.bin"),
		Size:             0,
		ContentHash:      "",
		Lifecycle:        types.ResourceLifecycleTemporary,
		ExpiresAt:        &expiresAt,
		State:            types.ResourceStateActive,
	}, types.ResourceOwnerTemporaryDocument, "tmp-lock-expiry", types.ResourceRelationAttachment)

	holderTx := db.WithContext(ctx).Begin()
	require.NoError(t, holderTx.Error)
	holderReleased := false
	defer func() {
		if !holderReleased {
			_ = holderTx.Rollback()
		}
	}()

	var holderPID int
	require.NoError(t, holderTx.Raw("SELECT pg_catalog.pg_backend_pid()").Scan(&holderPID).Error)
	require.NotZero(t, holderPID)

	var lockedID string
	require.NoError(t, holderTx.Raw(
		"SELECT id FROM resources WHERE id = ? FOR UPDATE", res.ID,
	).Scan(&lockedID).Error)
	require.Equal(t, res.ID, lockedID)
	require.True(t, time.Now().UTC().Before(*res.ExpiresAt),
		"holder must acquire row lock well before expires_at")

	type casOutcome struct {
		updated bool
		err     error
	}
	done := make(chan casOutcome, 1)
	callCtx, cancelCall := context.WithTimeout(ctx, 15*time.Second)
	defer cancelCall()

	go func() {
		updated, err := repo.InitializeLegacyContentHash(callCtx, interfaces.LegacyResourceHashInit{
			Expected:    cloneStoredResource(res),
			OwnerType:   types.ResourceOwnerTemporaryDocument,
			OwnerID:     "tmp-lock-expiry",
			ContentHash: testSHA256("expired-while-waiting-for-lock"),
			Size:        int64(len("expired-while-waiting-for-lock")),
		})
		done <- casOutcome{updated: updated, err: err}
	}()

	// Prove via PostgreSQL's own lock-wait metadata that the CAS transaction
	// passed its pre-tx expiry check and is actively waiting on holderPID's row
	// lock strictly BEFORE expires_at.
	var blockedPID int
	var observedBlockedAt time.Time
	pollDeadline := time.Now().UTC().Add(5 * time.Second)
	for time.Now().UTC().Before(pollDeadline) {
		select {
		case early := <-done:
			t.Fatalf("CAS returned before holder released row lock: updated=%v err=%v",
				early.updated, early.err)
		default:
		}
		var pid int
		err := db.WithContext(ctx).Raw(`SELECT pid
FROM pg_catalog.pg_stat_activity
WHERE datname = current_database()
  AND pid <> ?
  AND wait_event_type = 'Lock'
  AND ? = ANY(pg_catalog.pg_blocking_pids(pid))
LIMIT 1`, holderPID, holderPID).Scan(&pid).Error
		require.NoError(t, err)
		if pid != 0 {
			blockedPID = pid
			observedBlockedAt = time.Now().UTC()
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	require.NotZero(t, blockedPID, "CAS transaction must block on holder's PostgreSQL row lock")
	require.True(t, observedBlockedAt.Before(*res.ExpiresAt),
		"CAS must be observed waiting on the row lock before expiry (observed=%s expires_at=%s)",
		observedBlockedAt.Format(time.RFC3339Nano), res.ExpiresAt.Format(time.RFC3339Nano))

	// Hold the lock across expires_at, then release it.
	if waitDur := time.Until(*res.ExpiresAt) + 150*time.Millisecond; waitDur > 0 {
		timer := time.NewTimer(waitDur)
		select {
		case early := <-done:
			timer.Stop()
			t.Fatalf("CAS returned before holder released lock: updated=%v err=%v",
				early.updated, early.err)
		case <-ctx.Done():
			timer.Stop()
			t.Fatalf("context ended before expiry wait completed: %v", ctx.Err())
		case <-timer.C:
		}
	}
	require.True(t, time.Now().UTC().After(*res.ExpiresAt))
	select {
	case early := <-done:
		t.Fatalf("CAS returned before holder released lock: updated=%v err=%v",
			early.updated, early.err)
	default:
	}

	require.NoError(t, holderTx.Rollback().Error)
	holderReleased = true

	var outcome casOutcome
	select {
	case outcome = <-done:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for CAS to finish after lock release: %v", ctx.Err())
	}
	require.ErrorIs(t, outcome.err, ErrLegacyResourceHashConflict)
	require.False(t, outcome.updated)

	var after types.StoredResource
	require.NoError(t, db.WithContext(ctx).Unscoped().Where("id = ?", res.ID).First(&after).Error)
	require.Empty(t, after.ContentHash, "resource expired while waiting for row lock must not be updated")
	require.Zero(t, after.Size)
}
