package router

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	filesvc "github.com/Tencent/WeKnora/internal/application/service/file"
	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/database"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var (
	personalKBTemplateOnce sync.Once
	personalKBTemplatePath string
	personalKBTemplateErr  error
)

func personalKBMigrationTemplate() (string, error) {
	personalKBTemplateOnce.Do(func() {
		root, err := filepath.Abs("../..")
		if err != nil {
			personalKBTemplateErr = err
			return
		}
		cwd, err := os.Getwd()
		if err != nil {
			personalKBTemplateErr = err
			return
		}
		if err := os.Chdir(root); err != nil {
			personalKBTemplateErr = err
			return
		}
		dir, err := os.MkdirTemp("", "personal-kb-template-")
		if err != nil {
			_ = os.Chdir(cwd)
			personalKBTemplateErr = err
			return
		}
		template := filepath.Join(dir, "template.sqlite")
		personalKBTemplateErr = database.RunMigrationsWithOptions(
			"sqlite3://unused",
			database.MigrationOptions{SQLiteDBPath: template},
		)
		_ = os.Chdir(cwd)
		if personalKBTemplateErr == nil {
			personalKBTemplatePath = template
		}
	})
	return personalKBTemplatePath, personalKBTemplateErr
}

func personalKBTestService(t *testing.T) (*service.AssetLifecycleService, *gorm.DB, context.Context, *types.Knowledge) {
	t.Helper()
	template, err := personalKBMigrationTemplate()
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "personal-kb.sqlite")
	raw, err := os.ReadFile(template)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, raw, 0o600))
	db, err := gorm.Open(
		sqlite.Open(path+"?_foreign_keys=on&_busy_timeout=5000"),
		&gorm.Config{Logger: logger.Default.LogMode(logger.Silent)},
	)
	require.NoError(t, err)
	conn, err := db.DB()
	require.NoError(t, err)
	conn.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = conn.Close() })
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
	return svc, db, ctx, doc
}

func TestPersonalKBTrashAndRestoreSQLite(t *testing.T) {
	svc, db, ctx, doc := personalKBTestService(t)
	result, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", Reason: "cleanup", OperationID: "op-trash"},
	)
	require.NoError(t, err)
	require.Equal(t, "trashed", result.Status)
	require.Equal(t, 1, result.DocumentCount)
	var kb struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
	require.NotNil(t, kb.DeletedAt)
	var deletedDoc struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledges WHERE id=?", doc.ID).Scan(&deletedDoc).Error)
	require.NotNil(t, deletedDoc.DeletedAt)
	var life struct {
		State string
	}
	require.NoError(
		t,
		db.Table("knowledge_asset_lifecycles").
			Select("state").
			Where("tenant_id=1 AND knowledge_id=?", doc.ID).
			Take(&life).
			Error,
	)
	require.Equal(t, string(assetlifecycle.Trashed), life.State)
	// Replay returns exact same container record.
	replay, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", Reason: "cleanup", OperationID: "op-trash"},
	)
	require.NoError(t, err)
	require.Equal(t, result.RecordID, replay.RecordID)
	list, err := svc.PersonalKBRecycleList(ctx, 1, 20)
	require.NoError(t, err)
	require.EqualValues(t, 1, list.Total)

	restored, err := svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{RecordID: result.RecordID, OperationID: "op-restore"},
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
	var restoredLife struct{ State string }
	require.NoError(
		t,
		db.Table("knowledge_asset_lifecycles").
			Select("state").
			Where("tenant_id=1 AND knowledge_id=?", doc.ID).
			Take(&restoredLife).
			Error,
	)
	require.Equal(t, string(assetlifecycle.Active), restoredLife.State)
}

func TestPersonalKBRejectsProtectedAndNonHomeSQLite(t *testing.T) {
	svc, db, ctx, doc := personalKBTestService(t)
	// Other tenant owner cannot qualify.
	otherCtx := types.WithPrincipal(
		types.WithCaller(
			context.Background(),
			types.Caller{UserID: "other-u", TenantID: 2, Role: types.TenantRoleOwner},
		),
		types.Principal{Type: types.PrincipalWebUser, ID: "other-u"},
	)
	otherCtx = types.WithExecutionTenant(otherCtx, 2)
	_, err := svc.PersonalKBTrash(otherCtx, service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb"})
	require.Error(t, err, "cross-tenant owner cannot qualify another tenant's personal KB")
	// Adding an organization member row blocks personal qualification.
	require.NoError(
		t,
		db.Exec("INSERT INTO organizations(id,name,owner_id,owner_tenant_id) VALUES('org-1','Org','owner-u',1)").Error,
	)
	require.NoError(
		t,
		db.Exec("INSERT INTO organization_tenant_members(organization_id,tenant_id,role,"+
			"representative_user_id) VALUES('org-1',1,'admin','owner-u')").Error,
	)
	_, err = svc.PersonalKBTrash(ctx, service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb"})
	require.ErrorIs(t, err, assetlifecycle.RejectPersonalKB(assetlifecycle.KBReasonOrganizationWorkspace))
	require.NoError(t, db.Exec("DELETE FROM organization_tenant_members").Error)
	require.NoError(t, db.Exec("DELETE FROM organizations").Error)
	// Sharing blocks personal qualification while the organization exists.
	require.NoError(
		t,
		db.Exec(
			"INSERT INTO organizations(id,name,owner_id,owner_tenant_id) VALUES('org-share','Org','owner-u',1)",
		).Error,
	)
	require.NoError(
		t,
		db.Exec("INSERT INTO kb_shares(id,organization_id,knowledge_base_id,"+
			"shared_by_user_id,source_tenant_id,permission) VALUES"+
			"('share-1','org-share','personal-kb','owner-u',1,'viewer')").Error,
	)
	_, err = svc.PersonalKBTrash(ctx, service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb"})
	require.ErrorIs(t, err, assetlifecycle.RejectPersonalKB(assetlifecycle.KBReasonOrganizationWorkspace))
	require.NoError(t, db.Exec("DELETE FROM kb_shares").Error)
	require.NoError(t, db.Exec("DELETE FROM organization_tenant_members WHERE organization_id='org-share'").Error)
	require.NoError(t, db.Exec("DELETE FROM kb_shares").Error)
	require.NoError(t, db.Exec("DELETE FROM organization_tenant_members WHERE organization_id='org-share'").Error)
	require.NoError(t, db.Exec("DELETE FROM organizations WHERE id='org-share'").Error)
	// Adding a second member blocks sole-owner personal qualification.
	require.NoError(
		t,
		db.Exec("INSERT INTO tenant_members(user_id,tenant_id,role,status,joined_at) VALUES"+
			"('other-u',1,'contributor','active',CURRENT_TIMESTAMP)").Error,
	)
	_, err = svc.PersonalKBTrash(ctx, service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb"})
	require.ErrorIs(t, err, assetlifecycle.RejectPersonalKB(assetlifecycle.KBReasonNotSolePersonalOwner))
	require.NoError(t, db.Exec("DELETE FROM tenant_members WHERE user_id='other-u' AND tenant_id=1").Error)
	// Adding source provenance blocks managed-source qualification.
	require.NoError(
		t,
		db.Exec(
			"UPDATE knowledges SET metadata=? WHERE id=?",
			`{"datasource_id":"ds-1","external_id":"ext-1"}`,
			doc.ID,
		).Error,
	)
	_, err = svc.PersonalKBTrash(ctx, service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb"})
	require.ErrorIs(t, err, assetlifecycle.RejectPersonalKB(assetlifecycle.KBReasonManagedOrProtectedSource))
	require.NoError(t, db.Exec("UPDATE knowledges SET metadata='{}' WHERE id=?", doc.ID).Error)
	// Core protection policy and publication/policy surfaces block the path.
	require.NoError(
		t,
		db.Exec(`INSERT INTO knowledge_asset_policies(tenant_id,knowledge_base_id,settings,core_protected)`+
			` VALUES(1,'personal-kb','{"single_delete_threshold":20,"daily_delete_threshold":50,`+
			`"ratio_percent":30,"ratio_minimum":5,"employee_restore_days":30,`+
			`"admin_restore_days":90}',true)`).Error,
	)
	_, err = svc.PersonalKBTrash(ctx, service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb"})
	require.ErrorIs(t, err, assetlifecycle.RejectPersonalKB(assetlifecycle.KBReasonCoreProtectedOrOtherOwner))
	require.NoError(
		t,
		db.Exec("DELETE FROM knowledge_asset_policies WHERE tenant_id=1 AND knowledge_base_id='personal-kb'").Error,
	)
	require.NoError(
		t,
		db.Exec(
			`INSERT INTO mcp_endpoints(id,tenant_id,name,knowledge_base_ids) VALUES('ep-1',1,'ep','["personal-kb"]')`,
		).Error,
	)
	_, err = svc.PersonalKBTrash(ctx, service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb"})
	require.ErrorIs(t, err, assetlifecycle.RejectPersonalKB(assetlifecycle.KBReasonPublishedOrPolicyBound))
	require.NoError(t, db.Exec("DELETE FROM mcp_endpoints WHERE id='ep-1'").Error)
	require.NoError(
		t,
		db.Exec(
			`INSERT INTO embed_channels(id,tenant_id,name,publish_token) VALUES('emb-1',1,'emb','synthetic-token')`,
		).Error,
	)
	_, err = svc.PersonalKBTrash(ctx, service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb"})
	require.ErrorIs(t, err, assetlifecycle.RejectPersonalKB(assetlifecycle.KBReasonPublishedOrPolicyBound))
	require.NoError(t, db.Exec("DELETE FROM embed_channels WHERE id='emb-1'").Error)
	require.NoError(
		t,
		db.Exec(`INSERT INTO tenant_portal_configs(tenant_id,status,display_name,created_by,updated_by)`+
			` VALUES(1,'published','synthetic','owner-u','owner-u')`).Error,
	)
	_, err = svc.PersonalKBTrash(ctx, service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb"})
	require.ErrorIs(t, err, assetlifecycle.RejectPersonalKB(assetlifecycle.KBReasonPublishedOrPolicyBound))
	require.NoError(t, db.Exec("DELETE FROM tenant_portal_configs WHERE tenant_id=1").Error)
	// Uploader metadata naming another member blocks as other-owner asset.
	require.NoError(
		t,
		db.Exec("UPDATE knowledges SET metadata=? WHERE id=?", `{"submitter":{"user_id":"other-u"}}`, doc.ID).Error,
	)
	_, err = svc.PersonalKBTrash(ctx, service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb"})
	require.ErrorIs(t, err, assetlifecycle.RejectPersonalKB(assetlifecycle.KBReasonCoreProtectedOrOtherOwner))
	require.NoError(t, db.Exec("UPDATE knowledges SET metadata='{}' WHERE id=?", doc.ID).Error)
	// A document mid-deletion blocks the container operation.
	require.NoError(t, db.Exec("UPDATE knowledges SET parse_status='deleting' WHERE id=?", doc.ID).Error)
	_, err = svc.PersonalKBTrash(ctx, service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb"})
	require.ErrorIs(t, err, assetlifecycle.RejectPersonalKB(assetlifecycle.KBReasonDeletingInProgress))
	require.NoError(t, db.Exec("UPDATE knowledges SET parse_status='completed' WHERE id=?", doc.ID).Error)
}

func personalKBSecondDoc(t *testing.T, db *gorm.DB) string {
	t.Helper()
	const id = "second-doc"
	require.NoError(
		t,
		db.Exec(
			`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,type,title,source,file_name,`+
				`parse_status,enable_status,channel,metadata,created_at,updated_at) VALUES`+
				`(?,1,'personal-kb','file','Second','manual','second.txt','completed',`+
				`'enabled','web','{}',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
			id,
		).Error,
	)
	return id
}

func TestPersonalKBTrashRollsBackAllDocumentsOnNthFailureSQLite(t *testing.T) {
	svc, db, ctx, doc := personalKBTestService(t)
	second := personalKBSecondDoc(t, db)
	require.NoError(t, db.Exec(`CREATE TRIGGER fail_second_personal_doc BEFORE INSERT ON knowledge_asset_events
WHEN NEW.knowledge_id='second-doc' AND NEW.to_state='trashed'
BEGIN SELECT RAISE(ABORT,'synthetic second document failure'); END`).Error)
	_, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "op-second-fail"},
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
		require.Nil(t, row.DeletedAt)
	}
}

func TestPersonalKBRestoreSecondDocumentFailureStaysInvisibleAndRetriesSQLite(t *testing.T) {
	svc, db, ctx, doc := personalKBTestService(t)
	second := personalKBSecondDoc(t, db)
	result, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "op-two-restore"},
	)
	require.NoError(t, err)
	require.Equal(t, 2, result.DocumentCount)
	require.NoError(t, db.Exec(`CREATE TRIGGER fail_second_restore BEFORE INSERT ON knowledge_asset_events
WHEN NEW.knowledge_id='second-doc' AND NEW.to_state='active'
BEGIN SELECT RAISE(ABORT,'synthetic second restore failure'); END`).Error)
	_, err = svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{RecordID: result.RecordID, OperationID: "restore-two-fail"},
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
			Where("to_state='active' AND operation_id LIKE ?", "%restore-two-fail%").
			Count(&restoredEvents).
			Error,
	)
	require.Zero(t, restoredEvents, "FinishRestore of the first document must roll back with the second failure")
	for _, id := range []string{doc.ID, second} {
		var life struct{ State string }
		require.NoError(
			t,
			db.Table("knowledge_asset_lifecycles").
				Select("state").
				Where("tenant_id=1 AND knowledge_id=?", id).
				Take(&life).
				Error,
		)
		require.Equal(t, string(assetlifecycle.Restoring), life.State, id)
	}
	require.NoError(t, db.Exec("DROP TRIGGER fail_second_restore").Error)
	retry, err := svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{RecordID: result.RecordID, OperationID: "restore-two-retry"},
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

func TestPersonalKBRestoreRevocationBeforeRetrySQLite(t *testing.T) {
	svc, db, ctx, doc := personalKBTestService(t)
	result, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "op-revoke"},
	)
	require.NoError(t, err)
	require.NoError(t, db.Exec(`CREATE TRIGGER fail_revoke_restore BEFORE INSERT ON knowledge_asset_events
WHEN NEW.to_state='active' BEGIN SELECT RAISE(ABORT,'synthetic restore failure'); END`).Error)
	_, err = svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{RecordID: result.RecordID, OperationID: "restore-before-revoke"},
	)
	require.Error(t, err)
	require.NoError(t, db.Exec("DROP TRIGGER fail_revoke_restore").Error)
	// Revoke the sole Owner role while the container is in durable restoring
	// state; retry must fail closed and keep the KB deleted.
	require.NoError(t, db.Exec("UPDATE tenant_members SET role='viewer' WHERE user_id='owner-u' AND tenant_id=1").Error)
	_, err = svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{RecordID: result.RecordID, OperationID: "restore-revoked"},
	)
	require.ErrorIs(t, err, assetlifecycle.RejectPersonalKB(assetlifecycle.KBReasonNotSolePersonalOwner))
	var kb struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
	require.NotNil(t, kb.DeletedAt)
	var docRow struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledges WHERE id=?", doc.ID).Scan(&docRow).Error)
	require.NotNil(t, docRow.DeletedAt)
	var record struct {
		Status     string
		RestoredAt *time.Time
	}
	require.NoError(
		t,
		db.Raw("SELECT status,restored_at FROM knowledge_base_trash_records WHERE id=?", result.RecordID).
			Scan(&record).
			Error,
	)
	require.Equal(t, "restoring", record.Status)
	require.Nil(t, record.RestoredAt)
	// A new sole Owner cannot bypass the original owner's qualification; a
	// restored-member owner can retry because the record still binds the owner.
	require.NoError(t, db.Exec("UPDATE tenant_members SET role='owner' WHERE user_id='owner-u' AND tenant_id=1").Error)
	retry, err := svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{RecordID: result.RecordID, OperationID: "restore-after-revoke"},
	)
	require.NoError(t, err)
	require.Equal(t, "restored", retry.Status)
}

func TestPersonalKBTrashRejectsMoreThan200SQLite(t *testing.T) {
	svc, db, ctx, _ := personalKBTestService(t)
	for i := 0; i < 200; i++ {
		require.NoError(
			t,
			db.Exec(
				`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,type,title,source,file_name,`+
					`parse_status,enable_status,channel,metadata,created_at,updated_at) VALUES`+
					`(?,?,?,?,?,?,?,?,?,?,?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
				fmt.Sprintf("extra-doc-%03d", i),
				1,
				"personal-kb",
				"file",
				"doc",
				"manual",
				fmt.Sprintf("d%d.txt", i),
				"completed",
				"enabled",
				"web",
				"{}",
			).Error,
		)
	}
	_, err := svc.PersonalKBTrash(ctx, service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb"})
	require.ErrorIs(t, err, assetlifecycle.RejectPersonalKB(assetlifecycle.KBReasonDocumentLimitExceeded))
	var records int64
	require.NoError(t, db.Table("knowledge_base_trash_records").Count(&records).Error)
	require.Zero(t, records)
}

func TestPersonalKBTrashAuditFailureRollsBackSQLite(t *testing.T) {
	svc, db, ctx, doc := personalKBTestService(t)
	require.NoError(t, db.Exec(`CREATE TRIGGER fail_personal_kb_audit BEFORE INSERT ON audit_logs
WHEN NEW.action='kb.trashed' BEGIN SELECT RAISE(ABORT,'synthetic audit failure'); END`).Error)
	_, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "audit-fail"},
	)
	require.Error(t, err)
	var container, docs int64
	require.NoError(t, db.Table("knowledge_base_trash_records").Count(&container).Error)
	require.Zero(t, container)
	require.NoError(t, db.Table("knowledge_trash_records").Count(&docs).Error)
	require.Zero(t, docs)
	var kb struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
	require.Nil(t, kb.DeletedAt)
	var docAlive struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledges WHERE id=?", doc.ID).Scan(&docAlive).Error)
	require.Nil(t, docAlive.DeletedAt)
}

func TestPersonalKBTrashAndRestorePreservesPreviouslyTrashedSQLite(t *testing.T) {
	svc, db, ctx, doc := personalKBTestService(t)
	// A child document already retained before the container operation must
	// not enter the container manifest or be revived by container restore.
	prior := &types.Knowledge{
		ID: "prior-trashed", TenantID: 1, KnowledgeBaseID: "personal-kb", Type: "file",
		Title: "Prior", Channel: "web", FileName: "prior.txt", FileType: "txt",
		ParseStatus: types.ParseStatusCompleted, EnableStatus: "enabled", Metadata: types.JSON(`{}`),
		UpdatedAt: time.Now().UTC(),
	}
	require.NoError(t, db.Create(prior).Error)
	require.NoError(t, db.Exec("UPDATE knowledges SET deleted_at=CURRENT_TIMESTAMP WHERE id=?", prior.ID).Error)
	result, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "op-mixed"},
	)
	require.NoError(t, err)
	require.Equal(t, 1, result.DocumentCount)
	var links int64
	require.NoError(
		t,
		db.Table("knowledge_base_trash_documents").
			Where("base_trash_record_id=? AND knowledge_id=?", result.RecordID, prior.ID).
			Count(&links).
			Error,
	)
	require.Zero(t, links)
	_, err = svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{RecordID: result.RecordID, OperationID: "restore-mixed"},
	)
	require.NoError(t, err)
	var priorRow struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledges WHERE id=?", prior.ID).Scan(&priorRow).Error)
	require.NotNil(t, priorRow.DeletedAt)
	var restoredRow struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledges WHERE id=?", doc.ID).Scan(&restoredRow).Error)
	require.Nil(t, restoredRow.DeletedAt)
}

func TestPersonalKBRestoreWindowAndRevocationSQLite(t *testing.T) {
	svc, db, ctx, doc := personalKBTestService(t)
	result, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "op-win"},
	)
	require.NoError(t, err)
	// A non-owner actor cannot restore the container.
	otherCtx := types.WithPrincipal(
		types.WithCaller(
			context.Background(),
			types.Caller{UserID: "other-u", TenantID: 2, Role: types.TenantRoleOwner},
		),
		types.Principal{Type: types.PrincipalWebUser, ID: "other-u"},
	)
	otherCtx = types.WithExecutionTenant(otherCtx, 2)
	_, err = svc.PersonalKBRestore(
		otherCtx,
		service.PersonalKBRestoreRequest{RecordID: result.RecordID, OperationID: "restore-cross"},
	)
	require.Error(t, err)
	var kb struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
	require.NotNil(t, kb.DeletedAt)
	var docRow struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledges WHERE id=?", doc.ID).Scan(&docRow).Error)
	require.NotNil(t, docRow.DeletedAt)

	// A policy with a one-day employee window still admits the qualified owner
	// immediately after trash.
	svc2, db2, ctx2, _ := personalKBTestService(t)
	require.NoError(
		t,
		db2.Exec(`INSERT INTO knowledge_asset_policies(tenant_id,knowledge_base_id,settings,core_protected)`+
			` VALUES(1,'personal-kb','{"single_delete_threshold":20,"daily_delete_threshold":50,`+
			`"ratio_percent":30,"ratio_minimum":5,"employee_restore_days":1,`+
			`"admin_restore_days":1}',false)`).Error,
	)
	result2, err := svc2.PersonalKBTrash(
		ctx2,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "op-window"},
	)
	require.NoError(t, err)
	restored, err := svc2.PersonalKBRestore(
		ctx2,
		service.PersonalKBRestoreRequest{RecordID: result2.RecordID, OperationID: "restore-window"},
	)
	require.NoError(t, err)
	require.Equal(t, "restored", restored.Status)
}

func TestPersonalKBRestoreRejectsExpiredWindowSQLite(t *testing.T) {
	svc, db, ctx, _ := personalKBTestService(t)
	old := time.Now().UTC().Add(-4 * 24 * time.Hour)
	require.NoError(
		t,
		db.Exec(`INSERT INTO knowledge_asset_policies(tenant_id,knowledge_base_id,settings,core_protected)`+
			` VALUES(1,'personal-kb','{"single_delete_threshold":20,"daily_delete_threshold":50,`+
			`"ratio_percent":30,"ratio_minimum":5,"employee_restore_days":1,`+
			`"admin_restore_days":2}',false)`).Error,
	)
	require.NoError(t, db.Exec(`INSERT INTO knowledge_base_personal_recovery_grants`+
		`(id,tenant_id,knowledge_base_id,owner_id,kb_updated_at,qualification_digest,`+
		`manifest_digest,document_count,issued_at) VALUES`+
		`('expired-grant',1,'personal-kb','owner-u',?,?,?,1,?)`,
		old, strings.Repeat("a", 64), strings.Repeat("b", 64), old).Error)
	require.NoError(t, db.Exec(`INSERT INTO knowledge_base_trash_records`+
		`(id,tenant_id,knowledge_base_id,actor_id,operation_id,request_hash,reason,`+
		`status,grant_id,kb_updated_at,trashed_at,document_count,manifest,manifest_digest,`+
		`snapshot,created_at) VALUES`+
		`('expired-record',1,'personal-kb','owner-u','old-op','hash','old','trashed',`+
		`'expired-grant',?,?,0,'[]','digest','{}',?)`,
		old, old, old).Error)
	_, err := svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{RecordID: "expired-record", OperationID: "restore-expired-window"},
	)
	require.ErrorIs(t, err, assetlifecycle.ErrPersonalKBRestoreWindow)
	var record struct {
		Status     string
		RestoredAt *time.Time
	}
	require.NoError(
		t,
		db.Raw("SELECT status,restored_at FROM knowledge_base_trash_records WHERE id='expired-record'").
			Scan(&record).
			Error,
	)
	require.Equal(t, "trashed", record.Status)
	require.Nil(t, record.RestoredAt)
}

func TestPersonalKBRestoreFailureRemainsInvisibleAndRetryableSQLite(t *testing.T) {
	svc, db, ctx, doc := personalKBTestService(t)
	result, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "op-fail-restore"},
	)
	require.NoError(t, err)
	require.NoError(t, db.Exec(`CREATE TRIGGER fail_personal_kb_restore BEFORE INSERT ON knowledge_asset_events
WHEN NEW.to_state='active' BEGIN SELECT RAISE(ABORT,'synthetic restore failure'); END`).Error)
	_, err = svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{RecordID: result.RecordID, OperationID: "restore-fail"},
	)
	require.Error(t, err)
	var kb struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
	require.NotNil(t, kb.DeletedAt, "failed container restore must keep the KB invisible")
	var docRow struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledges WHERE id=?", doc.ID).Scan(&docRow).Error)
	require.NotNil(t, docRow.DeletedAt)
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
	require.NoError(t, db.Exec("DROP TRIGGER fail_personal_kb_restore").Error)
	retry, err := svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{RecordID: result.RecordID, OperationID: "restore-retry"},
	)
	require.NoError(t, err)
	require.Equal(t, "restored", retry.Status)
}

func TestPersonalKBEmptyContainerTrashRestoreSQLite(t *testing.T) {
	svc, db, ctx, doc := personalKBTestService(t)
	require.NoError(
		t,
		db.Exec("DELETE FROM resource_bindings WHERE owner_type='knowledge' AND owner_id=?", doc.ID).Error,
	)
	require.NoError(t, db.Exec("DELETE FROM knowledges WHERE id=?", doc.ID).Error)
	result, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "op-empty"},
	)
	require.NoError(t, err)
	require.Equal(t, 0, result.DocumentCount)
	var kb struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
	require.NotNil(t, kb.DeletedAt)
	restored, err := svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{RecordID: result.RecordID, OperationID: "restore-empty"},
	)
	require.NoError(t, err)
	require.Equal(t, "restored", restored.Status)
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
	require.Nil(t, kb.DeletedAt)
}
