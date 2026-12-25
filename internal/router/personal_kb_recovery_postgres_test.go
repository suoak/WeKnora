package router

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	filesvc "github.com/Tencent/WeKnora/internal/application/service/file"
	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/database"
	"github.com/Tencent/WeKnora/internal/testutil/feishulegacy"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// personalKBPostgresFixture seeds a genuinely migrated disposable Postgres
// database. It never uses AutoMigrate or synthetic migration copies.
func personalKBPostgresFixture(
	t *testing.T,
) (*service.AssetLifecycleService, *gorm.DB, context.Context, *types.Knowledge, *service.AssetResourceAccessLoader) {
	t.Helper()
	if os.Getenv("REQUIRE_PERSONAL_KB_POSTGRES") == "1" && os.Getenv("FEISHU_LEGACY_TEST_DSN") == "" {
		t.Fatal("dedicated synthetic PostgreSQL DSN is required for the personal KB PostgreSQL suite")
	}
	dsn := feishulegacy.PrivateDSN(t)
	root, err := filepath.Abs("../..")
	require.NoError(t, err)
	t.Chdir(root)
	require.NoError(t, database.RunMigrations(dsn))
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	conn, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	var version int
	var dirty bool
	require.NoError(t, db.Raw("SELECT version,dirty FROM schema_migrations").Row().Scan(&version, &dirty))
	require.Equal(t, 3075, version)
	require.False(t, dirty)
	exec := func(q string, args ...any) { require.NoError(t, db.Exec(q, args...).Error) }
	exec("INSERT INTO tenants(id,name,business,status) VALUES" +
		"(1,'personal-home','synthetic','active'),(2,'other','synthetic','active')")
	exec("INSERT INTO users(id,username,email,password_hash,tenant_id,is_active) VALUES" +
		"('owner-u','owner','owner@example.invalid','synthetic',1,true)," +
		"('other-u','other','other@example.invalid','synthetic',2,true)")
	exec("INSERT INTO tenant_members(user_id,tenant_id,role,status,joined_at) VALUES" +
		"('owner-u',1,'owner','active',CURRENT_TIMESTAMP)," +
		"('other-u',2,'owner','active',CURRENT_TIMESTAMP)")
	exec("INSERT INTO knowledge_bases(id,name,tenant_id,creator_id,embedding_model_id," +
		"summary_model_id,type) VALUES" +
		"('personal-kb','My KB',1,'owner-u','','','document')")
	backend := &types.StorageBackend{
		ID: "personal-backend", TenantID: 1, Name: "local", Provider: "local",
		Status: types.StorageBackendStatusActive, Source: types.StorageBackendSourceUser, LegacyAlias: true,
	}
	require.NoError(t, db.Create(backend).Error)
	base := t.TempDir()
	t.Setenv("LOCAL_STORAGE_BASE_DIR", base)
	catalog := service.NewResourceCatalog(repository.NewResourceRepository(db))
	physical := filesvc.NewLocalFileService(base, "")
	storage := filesvc.NewResourceCatalogFileService(filesvc.NewBackendScopedFileService(backend.ID, physical), catalog)
	ctx := types.WithPrincipal(
		types.WithCaller(
			context.Background(),
			types.Caller{UserID: "owner-u", TenantID: 1, Role: types.TenantRoleOwner},
		),
		types.Principal{Type: types.PrincipalWebUser, ID: "owner-u"},
	)
	ctx = types.WithExecutionTenant(ctx, 1)
	content := []byte("personal original bytes remain")
	ref, err := storage.SaveBytes(ctx, content, 1, "original.txt", false)
	require.NoError(t, err)
	digest := sha256.Sum256(content)
	doc := &types.Knowledge{
		ID: "personal-doc", TenantID: 1, KnowledgeBaseID: "personal-kb",
		Type: "file", Title: "Personal doc", Channel: "web", FileName: "original.txt", FileType: "txt",
		FolderPath: "notes", FilePath: ref, FileSize: int64(len(content)), FileHash: hex.EncodeToString(digest[:]),
		ParseStatus: types.ParseStatusCompleted, EnableStatus: "enabled",
		Metadata: types.JSON(`{}`), UpdatedAt: time.Now().UTC(),
	}
	require.NoError(t, db.Create(doc).Error)
	require.NoError(t, catalog.Bind(ctx, ref, types.ResourceOwnerKnowledge, doc.ID, types.ResourceRelationSourceFile))
	loader := service.NewAssetResourceAccessLoader(db, repository.NewTenantAPIKeyRepository(db), nil, nil,
		service.NewDocumentReadPolicy(false, nil), nil)
	svc := service.NewAssetLifecycleService(db, loader, repository.NewTenantRepository(db), nil, nil)
	return svc, db, ctx, doc, loader
}

func TestPersonalKBTrashRestorePostgres(t *testing.T) {
	svc, db, ctx, doc, _ := personalKBPostgresFixture(t)
	result, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{
			KnowledgeBaseID: "personal-kb",
			Reason:          "postgres cleanup",
			OperationID:     "pg-trash",
		},
	)
	require.NoError(t, err)
	require.Equal(t, "trashed", result.Status)
	require.Equal(t, 1, result.DocumentCount)
	var kb struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
	require.NotNil(t, kb.DeletedAt)
	var life struct{ State string }
	require.NoError(
		t,
		db.Table("knowledge_asset_lifecycles").
			Select("state").
			Where("tenant_id=1 AND knowledge_id=?", doc.ID).
			Take(&life).
			Error,
	)
	require.Equal(t, string(assetlifecycle.Trashed), life.State)
	// Idempotent replay returns the same record without a second mutation.
	replay, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{
			KnowledgeBaseID: "personal-kb",
			Reason:          "postgres cleanup",
			OperationID:     "pg-trash",
		},
	)
	require.NoError(t, err)
	require.Equal(t, result.RecordID, replay.RecordID)
	// The raw deleted KB is hidden from the ordinary read guard while restoring.
	var deletedDoc struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledges WHERE id=?", doc.ID).Scan(&deletedDoc).Error)
	require.NotNil(t, deletedDoc.DeletedAt)
	list, err := svc.PersonalKBRecycleList(ctx, 1, 20)
	require.NoError(t, err)
	require.EqualValues(t, 1, list.Total)
	restored, err := svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{RecordID: result.RecordID, OperationID: "pg-restore"},
	)
	require.NoError(t, err)
	require.Equal(t, "restored", restored.Status)
	var alive struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&alive).Error)
	require.Nil(t, alive.DeletedAt)
	var docAlive struct {
		DeletedAt    *time.Time
		EnableStatus string
	}
	require.NoError(
		t,
		db.Raw("SELECT deleted_at,enable_status FROM knowledges WHERE id=?", doc.ID).Scan(&docAlive).Error,
	)
	require.Nil(t, docAlive.DeletedAt)
	require.Equal(t, "enabled", docAlive.EnableStatus)
	var fileRows int64
	require.NoError(t, db.Table("resources").Where("tenant_id=1 AND state='active'").Count(&fileRows).Error)
	require.GreaterOrEqual(t, fileRows, int64(1))
}

func TestPersonalKBProtectedAndRoleMatrixPostgres(t *testing.T) {
	svc, db, ctx, doc, _ := personalKBPostgresFixture(t)
	_, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "pg-protected"},
	)
	require.NoError(t, err)
	// Revocation of the only owner role after trash blocks both list and restore.
	require.NoError(t, db.Exec("UPDATE tenant_members SET role='viewer' WHERE user_id='owner-u' AND tenant_id=1").Error)
	_, err = svc.PersonalKBRecycleList(ctx, 1, 20)
	require.Error(t, err)
	_, err = svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{RecordID: "00000000-0000-0000-0000-000000000000", OperationID: "pg-revoked"},
	)
	require.Error(t, err)
	require.NoError(t, db.Exec("UPDATE tenant_members SET role='owner' WHERE user_id='owner-u' AND tenant_id=1").Error)
	// Another tenant cannot qualify or restore the retained container.
	otherCtx := types.WithExecutionTenant(
		types.WithPrincipal(
			types.WithCaller(
				context.Background(),
				types.Caller{UserID: "other-u", TenantID: 2, Role: types.TenantRoleOwner},
			),
			types.Principal{Type: types.PrincipalWebUser, ID: "other-u"},
		),
		2,
	)
	_, err = svc.PersonalKBTrash(
		otherCtx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "pg-cross"},
	)
	require.Error(t, err)
	var records int64
	require.NoError(t, db.Table("knowledge_base_trash_records").Count(&records).Error)
	require.EqualValues(t, 1, records)
	// The durable DB trigger rejects a direct KB restore or manual relation insert
	// while the container remains retained.
	if db.Exec("UPDATE knowledge_bases SET deleted_at=NULL WHERE id='personal-kb'").Error == nil {
		t.Fatal("direct KB restore bypassed the restoring container record")
	}
	if db.Exec("INSERT INTO kb_shares(id,organization_id,knowledge_base_id,"+
		"shared_by_user_id,source_tenant_id,permission) VALUES"+
		"('x','o','personal-kb','owner-u',1,'viewer')").Error == nil {
		t.Fatal("relation insert was admitted for a retained personal KB")
	}
	_ = doc
}

func TestPersonalKBTrashAuditFailureRollsBackPostgres(t *testing.T) {
	svc, db, ctx, doc, _ := personalKBPostgresFixture(t)
	require.NoError(t, db.Exec(`CREATE FUNCTION fail_pg_personal_kb_audit() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN IF NEW.action='kb.trashed' THEN RAISE EXCEPTION 'synthetic audit failure'; END IF; RETURN NEW; END $$`).Error)
	require.NoError(t, db.Exec(`CREATE TRIGGER fail_pg_personal_kb_audit BEFORE INSERT ON audit_logs
FOR EACH ROW EXECUTE FUNCTION fail_pg_personal_kb_audit()`).Error)
	_, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "pg-audit-fail"},
	)
	require.Error(t, err)
	var container, docs int64
	require.NoError(t, db.Table("knowledge_base_trash_records").Count(&container).Error)
	require.NoError(t, db.Table("knowledge_trash_records").Count(&docs).Error)
	require.Zero(t, container)
	require.Zero(t, docs)
	var kb struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
	require.Nil(t, kb.DeletedAt)
	var docAlive struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledges WHERE id=?", doc.ID).Scan(&docAlive).Error)
	require.Nil(t, docAlive.DeletedAt)
}

func TestPersonalKBRestoreFailureAndRetryPostgres(t *testing.T) {
	svc, db, ctx, doc, _ := personalKBPostgresFixture(t)
	result, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "pg-fail-restore"},
	)
	require.NoError(t, err)
	require.NoError(t, db.Exec(`CREATE FUNCTION fail_pg_personal_kb_restore() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN IF NEW.to_state='active' THEN RAISE EXCEPTION 'synthetic restore failure'; END IF; RETURN NEW; END $$`).Error)
	require.NoError(t, db.Exec(`CREATE TRIGGER fail_pg_personal_kb_restore BEFORE INSERT ON knowledge_asset_events
FOR EACH ROW EXECUTE FUNCTION fail_pg_personal_kb_restore()`).Error)
	_, err = svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{RecordID: result.RecordID, OperationID: "pg-restore-fail"},
	)
	require.Error(t, err)
	var kb struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
	require.NotNil(t, kb.DeletedAt)
	var container struct {
		Status     string
		RestoredAt *time.Time
	}
	require.NoError(
		t,
		db.Raw("SELECT status,restored_at FROM knowledge_base_trash_records WHERE id=?", result.RecordID).
			Scan(&container).
			Error,
	)
	require.Equal(t, "restoring", container.Status)
	require.Nil(t, container.RestoredAt)
	var attempts int64
	require.NoError(
		t,
		db.Table("knowledge_base_recovery_attempts").
			Where("base_trash_record_id=? AND outcome='failed'", result.RecordID).
			Count(&attempts).
			Error,
	)
	require.GreaterOrEqual(t, attempts, int64(1))
	require.NoError(t, db.Exec("DROP TRIGGER fail_pg_personal_kb_restore ON knowledge_asset_events").Error)
	retry, err := svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{RecordID: result.RecordID, OperationID: "pg-restore-retry"},
	)
	require.NoError(t, err)
	require.Equal(t, "restored", retry.Status)
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledges WHERE id=?", doc.ID).Scan(&kb).Error)
	require.Nil(t, kb.DeletedAt)
}

func TestPersonalKBTrashRollsBackAllDocumentsOnNthFailurePostgres(t *testing.T) {
	svc, db, ctx, doc, _ := personalKBPostgresFixture(t)
	second := "pg-second-doc"
	require.NoError(
		t,
		db.Exec(
			`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,type,title,source,file_name,`+
				`parse_status,enable_status,channel,metadata,created_at,updated_at) VALUES`+
				`(?,1,'personal-kb','file','Second','manual','second.txt','completed',`+
				`'enabled','web','{}',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
			second,
		).Error,
	)
	require.NoError(t, db.Exec(`CREATE FUNCTION fail_pg_second_trash() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN IF NEW.knowledge_id='pg-second-doc' AND NEW.to_state='trashed' THEN`+
		` RAISE EXCEPTION 'synthetic second document failure'; END IF; RETURN NEW; END $$`).Error)
	require.NoError(t, db.Exec(`CREATE TRIGGER fail_pg_second_trash BEFORE INSERT ON knowledge_asset_events
FOR EACH ROW EXECUTE FUNCTION fail_pg_second_trash()`).Error)
	_, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "pg-second-trash-fail"},
	)
	require.Error(t, err)
	for _, table := range []string{
		"knowledge_base_trash_records", "knowledge_trash_records", "knowledge_base_trash_documents",
	} {
		var count int64
		require.NoError(t, db.Table(table).Count(&count).Error)
		require.Zero(t, count, table)
	}
	var kb struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
	require.Nil(t, kb.DeletedAt)
	for _, id := range []string{doc.ID, second} {
		var row struct{ DeletedAt *time.Time }
		require.NoError(t, db.Raw("SELECT deleted_at FROM knowledges WHERE id=?", id).Scan(&row).Error)
		require.Nil(t, row.DeletedAt, id)
	}
	// Retry without the fault succeeds atomically for both documents.
	require.NoError(t, db.Exec("DROP TRIGGER fail_pg_second_trash ON knowledge_asset_events").Error)
	result, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "pg-second-trash-retry"},
	)
	require.NoError(t, err)
	require.Equal(t, 2, result.DocumentCount)
}

func TestPersonalKBRestoreSecondDocumentFailureStaysInvisiblePostgres(t *testing.T) {
	svc, db, ctx, doc, _ := personalKBPostgresFixture(t)
	second := "pg-second-doc"
	require.NoError(
		t,
		db.Exec(
			`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,type,title,source,file_name,`+
				`parse_status,enable_status,channel,metadata,created_at,updated_at) VALUES`+
				`(?,1,'personal-kb','file','Second','manual','second.txt','completed',`+
				`'enabled','web','{}',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
			second,
		).Error,
	)
	result, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "pg-two-restore"},
	)
	require.NoError(t, err)
	require.NoError(t, db.Exec(`CREATE FUNCTION fail_pg_second_restore() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN IF NEW.knowledge_id='pg-second-doc' AND NEW.to_state='active' THEN`+
		` RAISE EXCEPTION 'synthetic second restore failure'; END IF; RETURN NEW; END $$`).Error)
	require.NoError(t, db.Exec(`CREATE TRIGGER fail_pg_second_restore BEFORE INSERT ON knowledge_asset_events
FOR EACH ROW EXECUTE FUNCTION fail_pg_second_restore()`).Error)
	_, err = svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{RecordID: result.RecordID, OperationID: "pg-restore-two-fail"},
	)
	require.Error(t, err)
	var kb struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
	require.NotNil(t, kb.DeletedAt)
	for _, id := range []string{doc.ID, second} {
		var row struct{ DeletedAt *time.Time }
		require.NoError(t, db.Raw("SELECT deleted_at FROM knowledges WHERE id=?", id).Scan(&row).Error)
		require.NotNil(t, row.DeletedAt, id)
	}
	var restoredEvents int64
	require.NoError(
		t,
		db.Table("knowledge_asset_events").
			Where("to_state='active' AND operation_id LIKE ?", "%pg-restore-two-fail%").
			Count(&restoredEvents).
			Error,
	)
	require.Zero(t, restoredEvents, "FinishRestore of the first document must roll back with the second failure")
	var container struct {
		Status     string
		RestoredAt *time.Time
	}
	require.NoError(
		t,
		db.Raw("SELECT status,restored_at FROM knowledge_base_trash_records WHERE id=?", result.RecordID).
			Scan(&container).
			Error,
	)
	require.Equal(t, "restoring", container.Status)
	require.Nil(t, container.RestoredAt)
	var attempts int64
	require.NoError(
		t,
		db.Table("knowledge_base_recovery_attempts").
			Where("base_trash_record_id=? AND outcome='failed'", result.RecordID).
			Count(&attempts).
			Error,
	)
	require.GreaterOrEqual(t, attempts, int64(1))
	require.NoError(t, db.Exec("DROP TRIGGER fail_pg_second_restore ON knowledge_asset_events").Error)
	retry, err := svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{RecordID: result.RecordID, OperationID: "pg-restore-two-retry"},
	)
	require.NoError(t, err)
	require.Equal(t, "restored", retry.Status)
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
	require.Nil(t, kb.DeletedAt)
	for _, id := range []string{doc.ID, second} {
		var row struct{ DeletedAt *time.Time }
		require.NoError(t, db.Raw("SELECT deleted_at FROM knowledges WHERE id=?", id).Scan(&row).Error)
		require.Nil(t, row.DeletedAt, id)
	}
}

func TestPersonalKBConcurrentTrashSerializesPostgres(t *testing.T) {
	svc, db, ctx, _, _ := personalKBPostgresFixture(t)
	var wg sync.WaitGroup
	results := make([]error, 2)
	records := make([]string, 2)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r, err := svc.PersonalKBTrash(
				ctx,
				service.PersonalKBTrashRequest{
					KnowledgeBaseID: "personal-kb",
					OperationID:     fmt.Sprintf("pg-race-%d", i),
				},
			)
			results[i] = err
			if r != nil {
				records[i] = r.RecordID
			}
		}(i)
	}
	wg.Wait()
	success := 0
	for _, err := range results {
		if err == nil {
			success++
		}
	}
	require.Equal(t, 1, success, "one request must win and one must observe a retained container")
	var container int64
	require.NoError(t, db.Table("knowledge_base_trash_records").Count(&container).Error)
	require.EqualValues(t, 1, container)
	// Confirm the loser did not emit partial per-document trash records.
	var docRecords int64
	require.NoError(t, db.Table("knowledge_trash_records").Count(&docRecords).Error)
	require.EqualValues(t, 1, docRecords)
}

func TestPersonalKBRejectionsPostgres(t *testing.T) {
	svc, db, ctx, doc, _ := personalKBPostgresFixture(t)
	// A document with a managed-source marker is rejected before any write.
	require.NoError(
		t,
		db.Exec(`UPDATE knowledges SET metadata='{"datasource_id":"synthetic-source"}' WHERE id=?`, doc.ID).Error,
	)
	_, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "pg-source"},
	)
	require.ErrorIs(t, err, assetlifecycle.RejectPersonalKB(assetlifecycle.KBReasonManagedOrProtectedSource))
	require.NoError(t, db.Exec(`UPDATE knowledges SET metadata='{}' WHERE id=?`, doc.ID).Error)
	// A policy row with core_protected blocks.
	require.NoError(
		t,
		db.Exec(`INSERT INTO knowledge_asset_policies(tenant_id,knowledge_base_id,settings,core_protected)`+
			` VALUES(1,'personal-kb','{"single_delete_threshold":20,"daily_delete_threshold":50,`+
			`"ratio_percent":30,"ratio_minimum":5,"employee_restore_days":30,`+
			`"admin_restore_days":90}',true)`).Error,
	)
	_, err = svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "pg-core"},
	)
	require.ErrorIs(t, err, assetlifecycle.RejectPersonalKB(assetlifecycle.KBReasonCoreProtectedOrOtherOwner))
	require.NoError(
		t,
		db.Exec("DELETE FROM knowledge_asset_policies WHERE tenant_id=1 AND knowledge_base_id='personal-kb'").Error,
	)
	// A Personal MCP/API key principal is denied for this container path.
	keyCtx := types.WithTenantAPIKeyScope(
		ctx,
		types.TenantAPIKeyScope{
			KeyID:        1,
			ScopeType:    types.APIKeyScopeUserMCP,
			Capabilities: types.StringArray{"retrieve"},
		},
	)
	_, err = svc.PersonalKBTrash(
		keyCtx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "pg-key"},
	)
	require.ErrorIs(t, err, access.ErrForbidden)
	// The original active file and KB remain untouched after rejected attempts.
	var active int64
	require.NoError(t, db.Table("resources").Where("tenant_id=1 AND state='active'").Count(&active).Error)
	require.GreaterOrEqual(t, active, int64(1))
	var container int64
	require.NoError(t, db.Table("knowledge_base_trash_records").Count(&container).Error)
	require.Zero(t, container)
	// Another tenant owner and a second member are rejected.
	otherCtx := types.WithExecutionTenant(
		types.WithPrincipal(
			types.WithCaller(
				context.Background(),
				types.Caller{UserID: "other-u", TenantID: 2, Role: types.TenantRoleOwner},
			),
			types.Principal{Type: types.PrincipalWebUser, ID: "other-u"},
		),
		2,
	)
	_, err = svc.PersonalKBTrash(
		otherCtx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "pg-other-tenant"},
	)
	require.Error(t, err)
	require.NoError(
		t,
		db.Exec("INSERT INTO tenant_members(user_id,tenant_id,role,status,joined_at) VALUES"+
			"('other-u',1,'contributor','active',CURRENT_TIMESTAMP)").Error,
	)
	_, err = svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "pg-two-members"},
	)
	require.ErrorIs(t, err, assetlifecycle.RejectPersonalKB(assetlifecycle.KBReasonNotSolePersonalOwner))
}
