package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	filesvc "github.com/Tencent/WeKnora/internal/application/service/file"
	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/database"
	"github.com/Tencent/WeKnora/internal/testutil/feishulegacy"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// TestAssetManagedFeishuRecoverableTrashActualServicePostgres is a
// test-only reproduction of recoverable Trash for a genuinely published
// managed Feishu source through the real supported service composition.
//
// It deliberately expects successful recoverable Trash (require.NoError) and
// preserves the actual failure when the native PG write fence rejects the
// write caused by missing managed lifecycle protocol support. It never sets
// deleted_by_user, disables the fence, skips 003051, fabricates publication
// receipts, uses AutoMigrate, or substitutes the lower recycle store for the
// supported service entrypoint. A later reviewed recoverable protocol must
// make this unchanged test pass and add Restore/stale-ingestion/concurrency
// controls; this test intentionally does not implement or bypass that protocol.
func TestAssetManagedFeishuRecoverableTrashActualServicePostgres(t *testing.T) {
	dsn := feishulegacy.PrivateDSN(t)
	root, err := filepath.Abs("../../..")
	require.NoError(t, err)
	t.Chdir(root)
	// Formal migrations only. No AutoMigrate, trigger recreation or DDL bypass.
	require.NoError(t, database.RunMigrations(dsn))
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })

	// Verify the actual native 003051 write fence exists and is enabled.
	var fence struct {
		Enabled    string
		Definition string
	}
	require.NoError(t, db.Raw(`SELECT t.tgenabled AS enabled, pg_get_functiondef(t.tgfoid) AS definition
FROM pg_trigger t
WHERE t.tgrelid='knowledges'::regclass AND t.tgname='feishu_legacy_knowledge_fence'
  AND NOT t.tgisinternal`).Scan(&fence).Error)
	require.Equal(t, "O", fence.Enabled, "native Feishu knowledge write fence must be enabled")
	require.Contains(t, fence.Definition, "stale or unmanaged Feishu source write")
	require.Contains(t, fence.Definition, "deleted_by_user")
	var fenceCount int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM pg_trigger
WHERE NOT tgisinternal AND tgenabled='O'
  AND tgname IN ('feishu_legacy_knowledge_fence','feishu_legacy_chunk_fence','feishu_legacy_embedding_fence')`).
		Scan(&fenceCount).Error)
	require.EqualValues(t, 3, fenceCount, "all native Feishu write-fence triggers must be enabled")
	var version int
	var dirty bool
	require.NoError(t, db.Raw(`SELECT version,dirty FROM schema_migrations`).Row().Scan(&version, &dirty))
	require.False(t, dirty, "formal migrations must be clean")
	require.GreaterOrEqual(t, version, 3072)
	t.Logf("formal migrations clean: version=%d dirty=%v fence=enabled", version, dirty)

	baseDir := t.TempDir()
	t.Setenv("LOCAL_STORAGE_BASE_DIR", baseDir)
	tenant := &types.Tenant{ID: 809931, Name: "managed-feishu-service-trash", Status: "active"}
	require.NoError(t, db.Create(tenant).Error)
	backend := &types.StorageBackend{
		ID: uuid.NewString(), TenantID: tenant.ID, Name: "managed fixture local",
		Provider: "local", Status: types.StorageBackendStatusActive,
		Source: types.StorageBackendSourceUser, LegacyAlias: true,
	}
	require.NoError(t, db.Create(backend).Error)
	model := &types.Model{
		ID: uuid.NewString(), TenantID: tenant.ID, Name: "managed fixture embedding",
		Type: types.ModelTypeEmbedding, Source: types.ModelSourceRemote,
		Status:     types.ModelStatusActive,
		Parameters: types.ModelParameters{EmbeddingParameters: types.EmbeddingParameters{Dimension: 1024}},
	}
	require.NoError(t, db.Create(model).Error)
	kb := &types.KnowledgeBase{
		ID: uuid.NewString(), TenantID: tenant.ID, Name: "Managed Feishu source KB",
		Type: types.KnowledgeBaseTypeDocument, EmbeddingModelID: model.ID,
		IndexingStrategy: types.IndexingStrategy{WikiEnabled: true},
	}
	require.NoError(t, db.Create(kb).Error)
	ds := &types.DataSource{
		ID: uuid.NewString(), TenantID: tenant.ID, KnowledgeBaseID: kb.ID,
		Name: "Managed Feishu fixture", Type: types.ConnectorTypeFeishu,
		Status: types.DataSourceStatusActive, LegacyAccessState: "active",
		Config: types.JSON(`{}`),
	}
	require.NoError(t, db.Create(ds).Error)
	log := &types.SyncLog{
		ID: uuid.NewString(), DataSourceID: ds.ID, TenantID: tenant.ID,
		Status: types.SyncLogStatusRunning, ExecutionGeneration: 1, ExecutionClaimed: true,
	}
	require.NoError(t, db.Create(log).Error)

	userID := uuid.NewString()
	require.NoError(t, db.Create(&types.User{
		ID: userID, Username: "managed-editor", Email: userID + "@example.invalid",
		PasswordHash: "synthetic-not-a-password", TenantID: tenant.ID, IsActive: true,
	}).Error)
	require.NoError(t, db.Create(&types.TenantMember{
		UserID: userID, TenantID: tenant.ID,
		Role: types.TenantRoleContributor, Status: types.TenantMemberStatusActive,
	}).Error)

	// Build a genuine managed source through the real native protocol.
	publishCtx := types.WithSyncExecution(context.Background(), types.SyncExecution{
		DataSourceID: ds.ID, SyncLogID: log.ID, TenantID: tenant.ID, Generation: 1,
	})
	store := repository.NewFeishuLegacyStore(db)
	stamp, err := store.ModelStamp(publishCtx, model.ID)
	require.NoError(t, err)
	storageStamp, err := store.StorageStamp(publishCtx, tenant.ID, backend.ID)
	require.NoError(t, err)
	var persistedKB types.KnowledgeBase
	require.NoError(t, db.First(&persistedKB, "id=?", kb.ID).Error)
	require.True(t, persistedKB.IsWikiEnabled())
	body := "Managed Feishu recoverable Trash source body. Independent source and chunk identities."
	digest := sha256.Sum256([]byte(body))
	sourceHash := hex.EncodeToString(digest[:])
	require.Len(t, sourceHash, 64)
	externalID := "managed-feishu-source-1"
	item := &types.FetchedItem{
		ExternalID: externalID,
		UpdatedAt:  time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC),
		FileName:   "source.md", Title: "Managed Feishu source", Content: []byte(body),
	}
	resource, attempt, err := store.Begin(publishCtx, ds, item, sourceHash)
	require.NoError(t, err)
	require.NotEmpty(t, resource.ID)
	require.NotEmpty(t, attempt.ID)
	require.NotEqual(t, resource.ID, attempt.ID, "source and attempt identities stay independent")

	// Persist the archived source with the real backend-scoped local provider
	// and real resource catalog, in the attempt-owned location the native
	// publication expects. No synthetic binding is added; Publish itself
	// creates the exact Knowledge binding.
	catalog := NewResourceCatalog(repository.NewResourceRepository(db))
	scoped := filesvc.NewBackendScopedFileService(backend.ID, filesvc.NewLocalFileService(baseDir, ""))
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	part, err := writer.CreateFormFile("file", item.FileName)
	require.NoError(t, err)
	_, err = part.Write(item.Content)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	req := httptest.NewRequest("POST", "/", &form)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	require.NoError(t, req.ParseMultipartForm(2<<20))
	t.Cleanup(func() { _ = req.MultipartForm.RemoveAll() })
	physicalPath, err := scoped.SaveFile(publishCtx, req.MultipartForm.File["file"][0], tenant.ID, attempt.ID)
	require.NoError(t, err)
	require.True(t, strings.Contains(physicalPath, "/"+attempt.ID+"/"))
	filePath, err := catalog.Register(publishCtx, tenant.ID, physicalPath, interfaces.ResourceRegistration{
		Kind: "file", MimeType: "text/markdown", OriginalName: item.FileName,
		Size: int64(len(item.Content)), ContentHash: sourceHash,
	})
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(filePath, "resource://"), "source file uses the real catalog reference")

	metadata, err := json.Marshal(map[string]string{
		"datasource_id": ds.ID, "external_id": externalID,
	})
	require.NoError(t, err)
	chunkID := uuid.NewString()
	manifest := types.FeishuLegacyManifest{
		Knowledge: types.Knowledge{
			ID: resource.KnowledgeID, TenantID: tenant.ID, KnowledgeBaseID: kb.ID,
			Title: item.Title, Type: "file", Channel: types.ChannelFeishu,
			FileName: item.FileName, FileType: "md", FileHash: sourceHash,
			FilePath: filePath, FileSize: int64(len(item.Content)),
			EmbeddingModelID: model.ID, Metadata: types.JSON(metadata),
		},
		Chunks: []*types.Chunk{{
			ID: chunkID, TenantID: tenant.ID, KnowledgeBaseID: kb.ID,
			KnowledgeID: resource.KnowledgeID, Content: body,
			ChunkType: types.ChunkTypeText, IsEnabled: true, Metadata: types.JSON(`{}`),
		}},
		EmbeddingModelID: model.ID, KBConfigSHA256: repository.LegacyKBConfigHash(&persistedKB),
		ModelStamp: stamp, StorageBackendID: backend.ID, StorageStamp: storageStamp, Dimension: 1024,
	}
	vector := make([]float32, 1024)
	vector[0] = 1
	require.NoError(t, store.Prepare(publishCtx, ds, attempt, manifest, [][]float32{vector}))
	receipt, err := store.Publish(publishCtx, ds, attempt)
	require.NoError(t, err)
	require.EqualValues(t, 1, receipt.Chunks)
	require.EqualValues(t, 1, receipt.Vectors)
	require.EqualValues(t, 1, receipt.BM25Rows)
	require.Equal(t, resource.ID, receipt.ResourceID)
	require.Equal(t, attempt.ID, receipt.AttemptID)
	require.Equal(t, resource.KnowledgeID, receipt.KnowledgeID)
	returnedReceipt, err := store.Receipt(publishCtx, resource, attempt)
	require.NoError(t, err)
	require.Equal(t, receipt.ManifestSHA256, returnedReceipt.ManifestSHA256)
	require.Equal(t, attempt.ID, returnedReceipt.AttemptID)

	// Enable the real production read/lifecycle guards after genuine seed/publication.
	db = types.EnableLegacyReadGuards(db)
	db, err = types.EnableAssetLifecycleGuards(db)
	require.NoError(t, err)

	// Capture the immutable publication tuple before any lifecycle request.
	beforeTuple := managedFeishuServicePublicationTuple(t, db, resource.ID, attempt.ID)
	require.Equal(t, "active", beforeTuple.ResourceState)
	require.Equal(t, attempt.ID, beforeTuple.ActiveAttempt)
	require.Equal(t, attempt.ID, beforeTuple.CurrentAttempt)
	require.Equal(t, "published", beforeTuple.AttemptStatus)
	require.Equal(t, resource.Generation, beforeTuple.Generation)
	require.Equal(t, attempt.Generation, beforeTuple.AttemptGeneration)
	require.Equal(t, sourceHash, beforeTuple.SourceHash)
	require.Equal(t, resource.ID, beforeTuple.ResourceID)
	require.NotEmpty(t, beforeTuple.ManifestText)
	require.NotEmpty(t, beforeTuple.ReceiptText)
	var publishedRow struct {
		DeletedAt    *time.Time
		UpdatedAt    time.Time
		ParseStatus  string
		EnableStatus string
	}
	require.NoError(t, db.Raw(`SELECT deleted_at,updated_at,parse_status,enable_status FROM knowledges
WHERE id=? AND tenant_id=?`, resource.KnowledgeID, tenant.ID).Scan(&publishedRow).Error)
	require.Nil(t, publishedRow.DeletedAt)
	require.Equal(t, types.ParseStatusCompleted, publishedRow.ParseStatus)
	require.Equal(t, "enabled", publishedRow.EnableStatus)

	// Create a real published Wiki contribution through the selected producer.
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", kb.ID)
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_ACTIVE_FILE", "")
	wikiRepo := repository.NewWikiPageRepository(db)
	producer, _, err := repository.BeginWikiDocumentRefreshGeneration(
		types.WithExecutionTenant(context.Background(), tenant.ID), wikiRepo, kb.ID, resource.KnowledgeID)
	require.NoError(t, err)
	traced, trace := repository.StartWikiInputTrace(producer, resource.KnowledgeID)
	require.NotNil(t, trace)
	page := &types.WikiPage{
		ID: uuid.NewString(), TenantID: tenant.ID, KnowledgeBaseID: kb.ID,
		Slug: "concept/managed-feishu-source", Title: "Managed Feishu source page",
		Content: "Genuine managed source page body", PageType: types.WikiPageTypeConcept,
		Status: types.WikiPageStatusPublished, Version: 1,
		SourceRefs:     types.StringArray{resource.KnowledgeID},
		LastEditSource: types.WikiEditSourcePipeline,
	}
	require.NoError(t, wikiRepo.Create(traced, page))
	var sealSources string
	require.NoError(t, db.Raw(`SELECT source_versions FROM wiki_mcp_provenance WHERE page_id=? AND tenant_id=?`,
		page.ID, tenant.ID).Scan(&sealSources).Error)
	var seals map[string]string
	require.NoError(t, json.Unmarshal([]byte(sealSources), &seals))
	require.NotEmpty(t, seals[resource.KnowledgeID], "genuine producer seal must cover the managed source")

	// Build the real supported service composition and actor context.
	loader := NewAssetResourceAccessLoader(db, repository.NewTenantAPIKeyRepository(db), nil, nil,
		NewDocumentReadPolicy(false, nil), nil)
	assets := NewAssetLifecycleService(db, loader, repository.NewTenantRepository(db), nil, nil)
	knowledge := &knowledgeService{}
	configured, err := ConfigureKnowledgeAssetLifecycle(knowledge, assets)
	require.NoError(t, err)
	caller := types.Caller{UserID: userID, TenantID: tenant.ID, Role: types.TenantRoleContributor}
	ctx := types.WithPrincipal(types.WithCaller(context.Background(), caller),
		types.Principal{Type: types.PrincipalWebUser, ID: userID})
	ctx = types.WithExecutionTenant(ctx, tenant.ID)

	// The healthy current managed asset must be genuinely visible/readable
	// through the active publication tuple before the delete request.
	require.NoError(t, types.CheckAssetDocumentRead(db.WithContext(ctx), resource.KnowledgeID, kb.ID))
	require.NoError(t, types.CheckLegacySourceRead(db.WithContext(ctx), resource.KnowledgeID, kb.ID))
	require.NoError(t, managedFeishuServiceFileUnchanged(t, baseDir, beforeTuple.PhysicalPath, body))

	// Exercise the actual supported deletion entrypoint. It must reach the real
	// AssetLifecycleService/recycle Trash path rather than a test shortcut.
	err = configured.DeleteKnowledge(ctx, resource.KnowledgeID)
	if err != nil {
		t.Logf("actual supported-service DeleteKnowledge returned before lifecycle completion: %v", err)
		managedFeishuServiceAssertRollback(t, db, tenant.ID, kb.ID, resource.ID, attempt.ID,
			resource.KnowledgeID, ds.ID, externalID, page.ID, userID, publishedRow.UpdatedAt, beforeTuple)
	}
	require.NoError(t, err, "expected managed Feishu recoverable Trash through the supported service to succeed; "+
		"the actual native fence/service failure above must not be weakened")

	// Successful recoverable Trash assertions (will execute once the reviewed
	// managed lifecycle protocol is implemented; no expectation is relaxed here).
	managedFeishuServiceAssertTrashed(t, db, baseDir, tenant.ID, kb.ID, resource.ID, attempt.ID,
		resource.KnowledgeID, ds.ID, externalID, page.ID, chunkID, userID, body, beforeTuple)

	// Destructive/history/source-grant release guards remain unbypassed.
	var stillNotDeleted struct{ Count int64 }
	require.NoError(t, db.Raw(`SELECT count(*) FROM knowledges WHERE id=? AND tenant_id=? AND deleted_at IS NULL`,
		resource.KnowledgeID, tenant.ID).Scan(&stillNotDeleted.Count).Error)
	require.Zero(t, stillNotDeleted.Count)
	require.ErrorIs(t, types.CheckAssetDocumentRead(db.WithContext(ctx), resource.KnowledgeID, kb.ID),
		types.ErrAssetNotVisible)
	require.NoError(t, managedFeishuServiceFileUnchanged(t, baseDir, beforeTuple.PhysicalPath, body))
}

type managedFeishuServicePublication struct {
	ResourceState     string
	ActiveAttempt     string
	CurrentAttempt    string
	ResourceID        string
	Generation        int64
	AttemptStatus     string
	AttemptGeneration int64
	SourceHash        string
	ManifestText      string
	ReceiptText       string
	PhysicalPath      string
	ContentHash       string
	ResourceSize      int64
	ResourceLifecycle string
	ResourceDeletedAt *time.Time
}

func managedFeishuServicePublicationTuple(
	t *testing.T, db *gorm.DB, resourceID, attemptID string,
) managedFeishuServicePublication {
	t.Helper()
	var tuple managedFeishuServicePublication
	require.NoError(t, db.Raw(`SELECT state,active_attempt,current_attempt,generation,id
FROM feishu_legacy_resources WHERE id=?`, resourceID).Row().Scan(
		&tuple.ResourceState, &tuple.ActiveAttempt, &tuple.CurrentAttempt, &tuple.Generation, &tuple.ResourceID))
	require.NoError(t, db.Raw(`SELECT status,generation,source_hash,manifest::text,receipt::text
FROM feishu_legacy_attempts WHERE id=?`, attemptID).Row().Scan(
		&tuple.AttemptStatus, &tuple.AttemptGeneration, &tuple.SourceHash,
		&tuple.ManifestText, &tuple.ReceiptText))
	var binding struct{ ResourceID string }
	require.NoError(t, db.Raw(`SELECT resource_id FROM resource_bindings
WHERE tenant_id=(SELECT tenant_id FROM feishu_legacy_resources WHERE id=?)
  AND owner_type='knowledge' AND owner_id=(SELECT knowledge_id FROM feishu_legacy_resources WHERE id=?)
ORDER BY resource_id LIMIT 1`, resourceID, resourceID).Scan(&binding.ResourceID).Error)
	require.NotEmpty(t, binding.ResourceID)
	require.NoError(t, db.Raw(`SELECT physical_path,content_hash,size,lifecycle,deleted_at
FROM resources WHERE id=?`, binding.ResourceID).Row().Scan(
		&tuple.PhysicalPath, &tuple.ContentHash, &tuple.ResourceSize,
		&tuple.ResourceLifecycle, &tuple.ResourceDeletedAt))
	return tuple
}

func managedFeishuServiceLocalFile(t *testing.T, baseDir, physicalPath string) string {
	t.Helper()
	inner := physicalPath
	if _, providerPath, scoped := types.ParseStorageBackendPath(physicalPath); scoped {
		inner = providerPath
	}
	rel := strings.TrimPrefix(inner, "local://")
	require.NotEmpty(t, rel)
	return filepath.Join(baseDir, filepath.FromSlash(rel))
}

func managedFeishuServiceFileUnchanged(t *testing.T, baseDir, physicalPath, body string) error {
	t.Helper()
	content, err := os.ReadFile(managedFeishuServiceLocalFile(t, baseDir, physicalPath))
	if err != nil {
		return err
	}
	require.Equal(t, body, string(content), "original source bytes must remain physically retained")
	return nil
}

func managedFeishuServiceCount(t *testing.T, db *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	var count int64
	require.NoError(t, db.Raw(query, args...).Scan(&count).Error)
	return count
}

func managedFeishuServiceAssertRollback(
	t *testing.T, db *gorm.DB, tenantID uint64, kbID, resourceID, attemptID, knowledgeID,
	dsID, externalID, pageID, userID string, beforeUpdatedAt time.Time,
	before managedFeishuServicePublication,
) {
	t.Helper()
	// Metadata-only persistence checks only: no body bypass or hidden read.
	require.EqualValues(t, 1, managedFeishuServiceCount(t, db, `SELECT count(*) FROM knowledges
WHERE id=? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL AND updated_at=?`,
		knowledgeID, tenantID, kbID, beforeUpdatedAt),
		"failed Trash must roll back the knowledge visibility/timestamp update")
	after := managedFeishuServicePublicationTuple(t, db, resourceID, attemptID)
	require.Equal(t, before, after, "failed Trash must leave the publication tuple and resource bytes metadata unchanged")
	require.Zero(t, managedFeishuServiceCount(t, db, `SELECT count(*) FROM knowledge_trash_records
WHERE tenant_id=? AND knowledge_id=?`, tenantID, knowledgeID))
	require.Zero(t, managedFeishuServiceCount(t, db, `SELECT count(*) FROM knowledge_asset_lifecycles
WHERE tenant_id=? AND knowledge_id=?`, tenantID, knowledgeID))
	require.Zero(t, managedFeishuServiceCount(t, db, `SELECT count(*) FROM knowledge_asset_events
WHERE tenant_id=? AND knowledge_id=?`, tenantID, knowledgeID))
	require.Zero(t, managedFeishuServiceCount(t, db, `SELECT count(*) FROM knowledge_sync_suppressions
WHERE tenant_id=? AND data_source_id=? AND external_id=?`, tenantID, dsID, externalID))
	require.Zero(t, managedFeishuServiceCount(t, db, `SELECT count(*) FROM knowledge_asset_wiki_holds
WHERE tenant_id=? AND page_id=? AND knowledge_id=?`, tenantID, pageID, knowledgeID))
	require.Zero(t, managedFeishuServiceCount(t, db, `SELECT count(*) FROM resource_bindings
WHERE tenant_id=? AND owner_type='knowledge_asset' AND owner_id IN (
  SELECT id FROM knowledge_trash_records WHERE tenant_id=? AND knowledge_id=?)`, tenantID, tenantID, knowledgeID))
	require.Zero(t, managedFeishuServiceCount(t, db, `SELECT count(*) FROM audit_logs
WHERE tenant_id=? AND action=? AND target_id=?`, tenantID, types.AuditActionKnowledgeTrashed, knowledgeID))
	require.Zero(t, managedFeishuServiceCount(t, db, `SELECT count(*) FROM task_pending_ops
WHERE tenant_id=? AND task_type=? AND scope='knowledge_asset' AND scope_id=?`,
		tenantID, assetCancellationTask, knowledgeID))
	require.Zero(t, managedFeishuServiceCount(t, db, `SELECT count(*) FROM knowledges WHERE id=? AND deleted_at IS NOT NULL`,
		knowledgeID))
}

func managedFeishuServiceAssertTrashed(
	t *testing.T, db *gorm.DB, baseDir string, tenantID uint64, kbID, resourceID, attemptID,
	knowledgeID, dsID, externalID, pageID, chunkID, userID, body string,
	before managedFeishuServicePublication,
) {
	t.Helper()
	after := managedFeishuServicePublicationTuple(t, db, resourceID, attemptID)
	require.Equal(t, before.ResourceID, after.ResourceID, "recoverable Trash must preserve the source resource identity")
	require.Equal(t, before.ActiveAttempt, after.ActiveAttempt, "published active identity must remain bound")
	require.Equal(t, before.Generation, after.Generation, "source generation must remain unchanged by recoverable Trash")
	require.Equal(t, before.AttemptStatus, "published", "immutable published attempt status must be retained")
	require.Equal(t, before.AttemptStatus, after.AttemptStatus, "immutable native receipt status must not be rewritten")
	require.Equal(t, before.AttemptGeneration, after.AttemptGeneration)
	require.Equal(t, before.SourceHash, after.SourceHash)
	require.Equal(t, before.ManifestText, after.ManifestText, "immutable manifest identity must be retained")
	require.Equal(t, before.ReceiptText, after.ReceiptText, "immutable native receipt must be retained")
	require.Equal(t, before.ContentHash, after.ContentHash)
	require.Equal(t, before.ResourceSize, after.ResourceSize)
	require.Equal(t, before.PhysicalPath, after.PhysicalPath)
	require.Equal(t, before.ResourceLifecycle, after.ResourceLifecycle)
	var stored struct {
		State       string
		Lifecycle   string
		Size        int64
		ContentHash string
	}
	require.NoError(t, db.Raw(`SELECT state,lifecycle,size,content_hash FROM resources
WHERE id=(SELECT resource_id FROM resource_bindings WHERE tenant_id=? AND owner_type='knowledge' AND owner_id=? LIMIT 1)`,
		tenantID, knowledgeID).Row().Scan(&stored.State, &stored.Lifecycle, &stored.Size, &stored.ContentHash))
	require.Equal(t, types.ResourceStateActive, stored.State)
	require.Equal(t, types.ResourceLifecyclePersistent, stored.Lifecycle)
	require.Equal(t, int64(len(body)), stored.Size)
	digest := sha256.Sum256([]byte(body))
	require.Equal(t, hex.EncodeToString(digest[:]), stored.ContentHash)
	require.NoError(t, managedFeishuServiceFileUnchanged(t, baseDir, before.PhysicalPath, body))

	var chunk struct {
		ID      string
		Content string
	}
	require.NoError(t, db.Raw(`SELECT id,content FROM chunks WHERE tenant_id=? AND knowledge_id=? AND deleted_at IS NULL`,
		tenantID, knowledgeID).Row().Scan(&chunk.ID, &chunk.Content))
	require.Equal(t, chunkID, chunk.ID)
	require.Equal(t, body, chunk.Content)
	require.EqualValues(t, 1, managedFeishuServiceCount(t, db, `SELECT count(*) FROM embeddings
WHERE knowledge_id=? AND knowledge_base_id=?`, knowledgeID, kbID))

	var record recycle.TrashRecord
	require.NoError(t, db.Where("tenant_id=? AND knowledge_id=?", tenantID, knowledgeID).Take(&record).Error)
	require.Equal(t, kbID, record.KnowledgeBaseID)
	require.Equal(t, userID, record.ActorID)
	require.Nil(t, record.RestoredAt)
	var receipts []recycle.ResourceReceipt
	require.NoError(t, json.Unmarshal([]byte(record.Manifest), &receipts))
	require.Len(t, receipts, 1)
	require.Equal(t, hex.EncodeToString(digest[:]), receipts[0].SHA256)
	require.Equal(t, int64(len(body)), receipts[0].Size)

	var life struct {
		State   assetlifecycle.State
		Version int64
	}
	require.NoError(t, db.Table("knowledge_asset_lifecycles").Select("state,version").
		Where("tenant_id=? AND knowledge_id=?", tenantID, knowledgeID).Take(&life).Error)
	require.Equal(t, assetlifecycle.Trashed, life.State)
	require.EqualValues(t, 1, life.Version)
	var event struct {
		FromState   assetlifecycle.State
		ToState     assetlifecycle.State
		Cause       assetlifecycle.Cause
		ActorID     string
		FromVersion int64
		ToVersion   int64
	}
	require.NoError(t, db.Table("knowledge_asset_events").
		Select("from_state,to_state,cause,actor_id,from_version,to_version").
		Where("tenant_id=? AND knowledge_id=?", tenantID, knowledgeID).Take(&event).Error)
	require.Equal(t, assetlifecycle.Active, event.FromState)
	require.Equal(t, assetlifecycle.Trashed, event.ToState)
	require.Equal(t, assetlifecycle.UserTrash, event.Cause)
	require.Equal(t, userID, event.ActorID)
	require.EqualValues(t, 0, event.FromVersion)
	require.EqualValues(t, 1, event.ToVersion)

	require.EqualValues(t, 1, managedFeishuServiceCount(t, db, `SELECT count(*) FROM knowledge_sync_suppressions
WHERE tenant_id=? AND data_source_id=? AND external_id=? AND knowledge_id=? AND trash_record_id=? AND released_at IS NULL`,
		tenantID, dsID, externalID, knowledgeID, record.ID))
	require.EqualValues(t, 1, managedFeishuServiceCount(t, db, `SELECT count(*) FROM knowledge_asset_wiki_holds
WHERE tenant_id=? AND page_id=? AND knowledge_id=? AND trash_record_id=? AND resolved_at IS NULL
  AND page_version=(SELECT version FROM wiki_pages WHERE id=? AND tenant_id=?)`,
		tenantID, pageID, knowledgeID, record.ID, pageID, tenantID))
	require.EqualValues(t, 1, managedFeishuServiceCount(t, db, `SELECT count(*) FROM resource_bindings
WHERE tenant_id=? AND owner_type='knowledge_asset' AND owner_id=? AND relation='retained'`, tenantID, record.ID))
	require.EqualValues(t, 1, managedFeishuServiceCount(t, db, `SELECT count(*) FROM audit_logs
WHERE tenant_id=? AND action=? AND target_id=? AND actor_user_id=? AND actor_role=?`,
		tenantID, types.AuditActionKnowledgeTrashed, knowledgeID, userID, string(types.TenantRoleContributor)))
	require.EqualValues(t, 1, managedFeishuServiceCount(t, db, `SELECT count(*) FROM task_pending_ops
WHERE tenant_id=? AND task_type=? AND scope='knowledge_asset' AND scope_id=?`,
		tenantID, assetCancellationTask, knowledgeID))
	require.Zero(t, managedFeishuServiceCount(t, db, `SELECT count(*) FROM knowledges
WHERE id=? AND tenant_id=? AND deleted_at IS NULL`, knowledgeID, tenantID))
	require.EqualValues(t, 1, managedFeishuServiceCount(t, db, `SELECT count(*) FROM knowledges
WHERE id=? AND tenant_id=? AND deleted_at IS NOT NULL`, knowledgeID, tenantID))
	require.NoError(t, managedFeishuServiceFileUnchanged(t, baseDir, before.PhysicalPath, body))
}
