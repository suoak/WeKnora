package router

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/golang-migrate/migrate/v4"
	sqlite3migrate "github.com/golang-migrate/migrate/v4/database/sqlite3"
	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const round2InsertKnowledge = "INSERT INTO knowledges " +
	"(id,tenant_id,knowledge_base_id,type,title,source,file_name,parse_status," +
	"enable_status,channel,metadata,created_at,updated_at) VALUES " +
	"(?,?,?,'file',?,'manual',?,'completed','enabled','web','{}',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)"

const round2InsertPolicy = "INSERT INTO knowledge_asset_policies " +
	"(tenant_id,knowledge_base_id,settings,core_protected) VALUES (?,?,?,?)"

const round2InsertGrant = "INSERT INTO knowledge_base_personal_recovery_grants " +
	"(id,tenant_id,knowledge_base_id,owner_id,kb_updated_at,qualification_digest," +
	"manifest_digest,document_count,issued_at) VALUES (?,?,?,?,?,?,?,?,?)"

const round2InsertTrashRecord = "INSERT INTO knowledge_base_trash_records " +
	"(id,tenant_id,knowledge_base_id,actor_id,operation_id,request_hash,reason,status," +
	"grant_id,kb_updated_at,trashed_at,document_count,manifest,manifest_digest," +
	"snapshot,created_at) VALUES (?,?,?,?,?,?,?,'trashed',?,?,?,?,?,?,?,?)"

// insertPersonalKBExtraDoc inserts an additional completed, resource-less
// document into the qualifying personal KB.
func insertPersonalKBExtraDoc(t *testing.T, db *gorm.DB, id string) {
	t.Helper()
	require.NoError(t, db.Exec(round2InsertKnowledge,
		id, 1, "personal-kb", "Extra", id+".txt").Error)
}

func insertPersonalKBDoc(t *testing.T, db *gorm.DB, id, kbID string) {
	t.Helper()
	require.NoError(t, db.Exec(round2InsertKnowledge,
		id, 1, kbID, "Doc", id+".txt").Error)
}

const round2InsertModel = "INSERT INTO models " +
	"(id,tenant_id,name,display_name,type,source,parameters,status,deleted_at) " +
	"VALUES (?,?,?,?,'Embedding','local','{}',?,?)"

func insertPersonalKBModel(t *testing.T, db *gorm.DB, id, status string, deleted bool) {
	t.Helper()
	var deletedAt any
	if deleted {
		deletedAt = time.Now().UTC()
	}
	require.NoError(t, db.Exec(round2InsertModel, id, 1, id, id, status, deletedAt).Error)
}

func bindPersonalKBEmbeddingModel(t *testing.T, db *gorm.DB, docID, modelID string) {
	t.Helper()
	require.NoError(t, db.Exec("UPDATE knowledge_bases SET embedding_model_id=? WHERE id='personal-kb'", modelID).Error)
	require.NoError(t, db.Exec("UPDATE knowledges SET embedding_model_id=? WHERE id=?", modelID, docID).Error)
}

func assertZeroPersonalKBTrashWrites(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, table := range []string{
		"knowledge_base_personal_recovery_grants", "knowledge_base_trash_records",
		"knowledge_trash_records", "knowledge_base_trash_documents",
		"knowledge_base_recovery_attempts", "audit_logs",
	} {
		var count int64
		require.NoError(t, db.Table(table).Count(&count).Error)
		require.Zero(t, count, table)
	}
}

func TestPersonalKBRejectsUnusableEmbeddingModelSQLite(t *testing.T) {
	cases := []struct {
		name        string
		status      string
		deleted     bool
		mixedWithOK bool
	}{
		{name: "downloading", status: string(types.ModelStatusDownloading)},
		{name: "download_failed", status: string(types.ModelStatusDownloadFailed)},
		{name: "soft_deleted", status: string(types.ModelStatusActive), deleted: true},
		{name: "mixed_healthy_and_unusable", status: string(types.ModelStatusDownloading), mixedWithOK: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, db, ctx, doc := personalKBTestService(t)
			insertPersonalKBModel(t, db, "model-bad", tc.status, tc.deleted)
			if tc.mixedWithOK {
				insertPersonalKBModel(t, db, "model-good", string(types.ModelStatusActive), false)
				bindPersonalKBEmbeddingModel(t, db, doc.ID, "model-good")
				second := personalKBSecondDoc(t, db)
				require.NoError(t, db.Exec(
					"UPDATE knowledges SET embedding_model_id='model-bad' WHERE id=?", second).Error)
			} else {
				bindPersonalKBEmbeddingModel(t, db, doc.ID, "model-bad")
			}
			_, err := svc.PersonalKBTrash(ctx, service.PersonalKBTrashRequest{
				KnowledgeBaseID: "personal-kb", OperationID: "op-model-" + tc.name,
			})
			require.ErrorIs(t, err,
				assetlifecycle.RejectPersonalKB(assetlifecycle.KBReasonEmbeddingModelUnavailable))
			assertZeroPersonalKBTrashWrites(t, db)
			var kb struct{ DeletedAt *time.Time }
			require.NoError(t, db.Raw("SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
			require.Nil(t, kb.DeletedAt)
			var deletedDocs int64
			require.NoError(t, db.Table("knowledges").Where(
				"tenant_id=1 AND knowledge_base_id='personal-kb' AND deleted_at IS NOT NULL").Count(&deletedDocs).Error)
			require.Zero(t, deletedDocs)
		})
	}
}

func TestPersonalKBActiveEmbeddingModelRoundTripSQLite(t *testing.T) {
	svc, db, ctx, doc := personalKBTestService(t)
	insertPersonalKBModel(t, db, "model-ok", string(types.ModelStatusActive), false)
	bindPersonalKBEmbeddingModel(t, db, doc.ID, "model-ok")
	result, err := svc.PersonalKBTrash(ctx, service.PersonalKBTrashRequest{
		KnowledgeBaseID: "personal-kb", OperationID: "op-active-model",
	})
	require.NoError(t, err)
	require.Equal(t, "trashed", result.Status)
	restored, err := svc.PersonalKBRestore(ctx, service.PersonalKBRestoreRequest{
		RecordID: result.RecordID, OperationID: "restore-active-model",
	})
	require.NoError(t, err)
	require.Equal(t, "restored", restored.Status)
	var row struct {
		DeletedAt *time.Time
		ModelID   string
	}
	require.NoError(t, db.Raw(
		"SELECT deleted_at,embedding_model_id AS model_id FROM knowledges WHERE id=?", doc.ID).
		Scan(&row).Error)
	require.Nil(t, row.DeletedAt)
	require.Equal(t, "model-ok", row.ModelID)
	var model struct {
		Status    string
		DeletedAt *time.Time
	}
	require.NoError(t, db.Raw("SELECT status,deleted_at FROM models WHERE id='model-ok'").Scan(&model).Error)
	require.Equal(t, string(types.ModelStatusActive), model.Status)
	require.Nil(t, model.DeletedAt)
}

func TestPersonalKBModelBecomesUnusableAfterPreflightSQLite(t *testing.T) {
	svc, db, ctx, doc := personalKBTestService(t)
	insertPersonalKBModel(t, db, "model-race", string(types.ModelStatusActive), false)
	bindPersonalKBEmbeddingModel(t, db, doc.ID, "model-race")
	var captures int32
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register(
		"test:personal_kb_model_race", func(tx *gorm.DB) {
			if tx.Statement.Table != "models" {
				return
			}
			if atomic.AddInt32(&captures, 1) != 2 {
				return
			}
			if err := tx.Session(&gorm.Session{NewDB: true, Context: context.Background()}).Exec(
				"UPDATE models SET status=? WHERE id=?",
				string(types.ModelStatusDownloadFailed), "model-race").Error; err != nil {
				_ = tx.AddError(err)
			}
		}))
	t.Cleanup(func() { _ = db.Callback().Query().Remove("test:personal_kb_model_race") })
	_, err := svc.PersonalKBTrash(ctx, service.PersonalKBTrashRequest{
		KnowledgeBaseID: "personal-kb", OperationID: "op-model-race",
	})
	require.ErrorIs(t, err,
		assetlifecycle.RejectPersonalKB(assetlifecycle.KBReasonEmbeddingModelUnavailable))
	require.GreaterOrEqual(t, atomic.LoadInt32(&captures), int32(2),
		"both preflight and locked model captures must run")
	assertZeroPersonalKBTrashWrites(t, db)
	var kb struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw("SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
	require.Nil(t, kb.DeletedAt)
}

func TestPersonalKBTrashAccepts200DocumentsAndRestoresSQLite(t *testing.T) {
	svc, db, ctx, doc := personalKBTestService(t)
	for i := 0; i < 199; i++ {
		insertPersonalKBExtraDoc(t, db, fmt.Sprintf("extra-doc-%03d", i))
	}
	result, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "op-200"},
	)
	require.NoError(t, err)
	require.Equal(t, 200, result.DocumentCount)
	var links int64
	require.NoError(t, db.Table("knowledge_base_trash_documents").
		Where("base_trash_record_id=?", result.RecordID).Count(&links).Error)
	require.EqualValues(t, 200, links)
	restored, err := svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{RecordID: result.RecordID, OperationID: "restore-200"},
	)
	require.NoError(t, err)
	require.Equal(t, "restored", restored.Status)
	var active int64
	require.NoError(t, db.Table("knowledges").
		Where("tenant_id=1 AND knowledge_base_id='personal-kb' AND deleted_at IS NULL").
		Count(&active).Error)
	require.EqualValues(t, 200, active)
	_ = doc
}

func TestPersonalKBRejectsNonRecoverableDocumentsSQLite(t *testing.T) {
	cases := []struct {
		name        string
		status      string
		pending     int
		mixedWithOK bool
	}{
		{name: "failed", status: "failed"},
		{name: "pending", status: "pending"},
		{name: "processing", status: "processing"},
		{name: "finalizing", status: "finalizing"},
		{name: "completed_pending_tasks", status: "completed", pending: 1},
		{name: "mixed_healthy_failed", status: "failed", mixedWithOK: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, db, ctx, doc := personalKBTestService(t)
			target := doc.ID
			if tc.mixedWithOK {
				target = personalKBSecondDoc(t, db)
			}
			require.NoError(t, db.Exec(
				"UPDATE knowledges SET parse_status=?, pending_subtasks_count=? WHERE id=?",
				tc.status, tc.pending, target).Error)
			_, err := svc.PersonalKBTrash(
				ctx,
				service.PersonalKBTrashRequest{
					KnowledgeBaseID: "personal-kb", OperationID: "op-nonrecoverable-" + tc.name,
				},
			)
			require.ErrorIs(t, err,
				assetlifecycle.RejectPersonalKB(assetlifecycle.KBReasonDocumentNotRecoverable))
			for _, table := range []string{
				"knowledge_base_trash_records", "knowledge_trash_records", "knowledge_base_trash_documents",
			} {
				var count int64
				require.NoError(t, db.Table(table).Count(&count).Error)
				require.Zero(t, count, table)
			}
			var kb struct{ DeletedAt *time.Time }
			require.NoError(t, db.Raw(
				"SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
			require.Nil(t, kb.DeletedAt)
			var active int64
			require.NoError(t, db.Table("knowledges").
				Where("tenant_id=1 AND knowledge_base_id='personal-kb' AND deleted_at IS NULL").
				Count(&active).Error)
			require.GreaterOrEqual(t, active, int64(1))
		})
	}
}

func TestPersonalKBTrashNthDocumentAuditRollsBackSQLite(t *testing.T) {
	svc, db, ctx, doc := personalKBTestService(t)
	second := personalKBSecondDoc(t, db)
	require.NoError(t, db.Exec("CREATE TRIGGER fail_second_doc_audit BEFORE INSERT ON audit_logs\n"+
		"WHEN NEW.action='knowledge.trashed' AND NEW.target_id='second-doc'\n"+
		"BEGIN SELECT RAISE(ABORT,'synthetic nth audit failure'); END").Error)
	_, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "op-nth-audit"},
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
	require.NoError(t, db.Raw(
		"SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
	require.Nil(t, kb.DeletedAt)
	for _, id := range []string{doc.ID, second} {
		var row struct{ DeletedAt *time.Time }
		require.NoError(t, db.Raw("SELECT deleted_at FROM knowledges WHERE id=?", id).Scan(&row).Error)
		require.Nil(t, row.DeletedAt, id)
	}
	require.NoError(t, db.Exec("DROP TRIGGER fail_second_doc_audit").Error)
	retry, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "op-nth-audit-retry"},
	)
	require.NoError(t, err)
	require.Equal(t, 2, retry.DocumentCount)
}

func TestPersonalKBRestoreNthDocumentAuditRollsBackAndRetriesSQLite(t *testing.T) {
	svc, db, ctx, doc := personalKBTestService(t)
	second := personalKBSecondDoc(t, db)
	result, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{
			KnowledgeBaseID: "personal-kb", OperationID: "op-restore-nth-audit",
		},
	)
	require.NoError(t, err)
	require.Equal(t, 2, result.DocumentCount)
	require.NoError(t, db.Exec("CREATE TRIGGER fail_second_restore_audit BEFORE INSERT ON audit_logs\n"+
		"WHEN NEW.action='knowledge.restored' AND NEW.target_id='second-doc'\n"+
		"BEGIN SELECT RAISE(ABORT,'synthetic nth restore audit failure'); END").Error)
	_, err = svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{
			RecordID: result.RecordID, OperationID: "restore-nth-audit-fail",
		},
	)
	require.Error(t, err)
	var kb struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw(
		"SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
	require.NotNil(t, kb.DeletedAt)
	for _, id := range []string{doc.ID, second} {
		var row struct{ DeletedAt *time.Time }
		require.NoError(t, db.Raw("SELECT deleted_at FROM knowledges WHERE id=?", id).Scan(&row).Error)
		require.NotNil(t, row.DeletedAt, id)
		var life struct{ State string }
		require.NoError(t, db.Table("knowledge_asset_lifecycles").Select("state").
			Where("tenant_id=1 AND knowledge_id=?", id).Take(&life).Error)
		require.Equal(t, string(assetlifecycle.Restoring), life.State, id)
	}
	require.NoError(t, db.Exec("DROP TRIGGER fail_second_restore_audit").Error)
	retry, err := svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{
			RecordID: result.RecordID, OperationID: "restore-nth-audit-retry",
		},
	)
	require.NoError(t, err)
	require.Equal(t, "restored", retry.Status)
}

func TestPersonalKBDocumentGuardsBlockNewActiveRowsSQLite(t *testing.T) {
	svc, db, _, _ := personalKBTestService(t)
	require.NoError(t, db.Exec("INSERT INTO knowledge_bases "+
		"(id,name,tenant_id,creator_id,embedding_model_id,summary_model_id,type) VALUES "+
		"('other-kb','Other',1,'owner-u','','','document')").Error)
	insertPersonalKBDoc(t, db, "other-doc", "other-kb")
	require.NoError(t, db.Exec("UPDATE knowledges SET title='renamed' WHERE id='other-doc'").Error)

	ctx := ctxForPersonalKBRound2()
	result, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "op-db-guard"},
	)
	require.NoError(t, err)
	// Direct INSERT into the retained personal KB must be rejected by the DB guard.
	insertErr := db.Exec(round2InsertKnowledge,
		"late-doc", 1, "personal-kb", "Late", "late.txt").Error
	require.Error(t, insertErr, "insert into retained personal KB must be blocked")
	// Moving an existing document from another KB into the retained container is blocked.
	err = db.Exec("UPDATE knowledges SET knowledge_base_id='personal-kb' WHERE id='other-doc'").Error
	require.Error(t, err, "moving a document into the retained container must be blocked")
	restored, err := svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{
			RecordID: result.RecordID, OperationID: "restore-db-guard",
		},
	)
	require.NoError(t, err)
	require.Equal(t, "restored", restored.Status)
	require.NoError(t, db.Exec("UPDATE knowledges SET title='moved-back' WHERE id='other-doc'").Error)
}

func TestPersonalKBRecoveryAttemptImmutableSQLite(t *testing.T) {
	svc, db, ctx, _ := personalKBTestService(t)
	result, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "op-attempt"},
	)
	require.NoError(t, err)
	_, err = svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{
			RecordID: result.RecordID, OperationID: "restore-attempt",
		},
	)
	require.NoError(t, err)
	var count int64
	require.NoError(t, db.Table("knowledge_base_recovery_attempts").Count(&count).Error)
	require.EqualValues(t, 1, count)
	err = db.Exec("UPDATE knowledge_base_recovery_attempts SET outcome='failed'").Error
	require.Error(t, err, "recovery attempts must be immutable")
	err = db.Exec("DELETE FROM knowledge_base_recovery_attempts").Error
	require.Error(t, err, "recovery attempts must be retained")
}

func TestPersonalKBAdminWindowRestoreSQLite(t *testing.T) {
	svc, db, _, doc := personalKBTestService(t)
	require.NoError(t, db.Exec("INSERT INTO users "+
		"(id,username,email,password_hash,tenant_id,is_active,is_system_admin) VALUES "+
		"('admin-u','admin','admin@example.invalid','synthetic',2,true,true)").Error)
	// Make the KB empty so the admin window restore exercises no per-document path.
	require.NoError(t, db.Exec(
		"DELETE FROM resource_bindings WHERE owner_type='knowledge' AND owner_id=?", doc.ID).Error)
	require.NoError(t, db.Exec("DELETE FROM knowledges WHERE id=?", doc.ID).Error)
	policy := "{" +
		"\"single_delete_threshold\":20,\"daily_delete_threshold\":50," +
		"\"ratio_percent\":30,\"ratio_minimum\":5," +
		"\"employee_restore_days\":1,\"admin_restore_days\":3}"
	require.NoError(t, db.Exec(round2InsertPolicy, 1, "personal-kb", policy, false).Error)
	var kbUpdated time.Time
	require.NoError(t, db.Raw(
		"SELECT updated_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kbUpdated).Error)
	old := time.Now().UTC().Add(-2 * 24 * time.Hour)
	selections := []recycle.Selection{}
	digest, err := recycle.PersonalContainerManifestDigest(1, "personal-kb", "owner-u", selections)
	require.NoError(t, err)
	require.NoError(t, db.Exec(round2InsertGrant,
		"admin-grant", 1, "personal-kb", "owner-u", kbUpdated,
		strings.Repeat("c", 64), digest, 0, old).Error)
	snapshotJSON := fmt.Sprintf(
		"{\"base\":{\"tenant_id\":1,\"owner_id\":\"owner-u\",\"knowledge_base_id\":\"personal-kb\","+
			"\"creator_id\":\"owner-u\",\"type\":\"document\",\"private_owner_id\":\"\"},"+
			"\"documents\":[],\"kb_updated_at\":%q}",
		kbUpdated.UTC().Format(time.RFC3339Nano))
	require.NoError(t, db.Exec(round2InsertTrashRecord,
		"admin-record", 1, "personal-kb", "owner-u", "old-admin-op", "hash", "old",
		"admin-grant", kbUpdated, old, 0, "[]", digest, snapshotJSON, old).Error)
	require.NoError(t, db.Exec(
		"UPDATE knowledge_bases SET deleted_at=? WHERE id='personal-kb'", old).Error)
	ownerCtx := ctxForPersonalKBRound2()
	_, err = svc.PersonalKBRestore(
		ownerCtx,
		service.PersonalKBRestoreRequest{RecordID: "admin-record", OperationID: "restore-owner-expired"},
	)
	require.ErrorIs(t, err, assetlifecycle.ErrPersonalKBRestoreWindow)
	adminCtx := types.WithPrincipal(
		types.WithCaller(
			context.Background(), types.Caller{UserID: "admin-u", TenantID: 2, Role: types.TenantRoleOwner},
		),
		types.Principal{Type: types.PrincipalWebUser, ID: "admin-u"},
	)
	adminCtx = types.WithExecutionTenant(adminCtx, 2)
	restored, err := svc.PersonalKBRestore(
		adminCtx,
		service.PersonalKBRestoreRequest{RecordID: "admin-record", OperationID: "restore-admin-window"},
	)
	require.NoError(t, err)
	require.Equal(t, "restored", restored.Status)
	var kb struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw(
		"SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
	require.Nil(t, kb.DeletedAt)
	var auditRole string
	require.NoError(t, db.Raw(
		"SELECT actor_role FROM audit_logs WHERE action='kb.restored' ORDER BY id DESC LIMIT 1").
		Scan(&auditRole).Error)
	require.Equal(t, "system_admin", auditRole)
}

// TestPersonalKBSQLite3072To3073Upgrade runs the real golang-migrate chain to
// the previous version, seeds data, then advances to the latest version.
// No version literal replaces the migrator.
func TestPersonalKBSQLite3072To3073Upgrade(t *testing.T) {
	root, err := filepath.Abs("../..")
	require.NoError(t, err)
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(root))
	t.Cleanup(func() { _ = os.Chdir(cwd) })
	path := filepath.Join(t.TempDir(), "upgrade-3072.sqlite")
	sqlDB, err := sql.Open("sqlite3", path+"?_foreign_keys=on")
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	driver, err := sqlite3migrate.WithInstance(sqlDB, &sqlite3migrate.Config{})
	require.NoError(t, err)
	m, err := migrate.NewWithDatabaseInstance("file://migrations/sqlite", "sqlite3", driver)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	numbers := sqliteMigrationNumbers(t, root)
	require.GreaterOrEqual(t, len(numbers), 2)
	previous := numbers[len(numbers)-2]
	latest := numbers[len(numbers)-1]
	require.NoError(t, m.Migrate(uint(previous)))
	_, err = sqlDB.Exec(
		"INSERT INTO tenants(id,name,business,status) VALUES(1,'upgrade-home','synthetic','active')")
	require.NoError(t, err)
	_, err = sqlDB.Exec("INSERT INTO users " +
		"(id,username,email,password_hash,tenant_id,is_active) VALUES " +
		"('owner-u','owner','owner@example.invalid','synthetic',1,true)")
	require.NoError(t, err)
	_, err = sqlDB.Exec("INSERT INTO tenant_members " +
		"(user_id,tenant_id,role,status,joined_at) VALUES " +
		"('owner-u',1,'owner','active',CURRENT_TIMESTAMP)")
	require.NoError(t, err)
	_, err = sqlDB.Exec("INSERT INTO knowledge_bases " +
		"(id,name,tenant_id,creator_id,embedding_model_id,summary_model_id,type) VALUES " +
		"('personal-kb','My KB',1,'owner-u','','','document')")
	require.NoError(t, err)
	_, err = sqlDB.Exec(round2InsertKnowledge,
		"upgrade-doc", 1, "personal-kb", "Doc", "doc.txt")
	require.NoError(t, err)
	require.NoError(t, m.Up())
	version, dirty, err := m.Version()
	require.NoError(t, err)
	require.Equal(t, uint(latest), version)
	require.False(t, dirty)
	var count int64
	require.NoError(t, sqlDB.QueryRow(
		"SELECT count(*) FROM knowledges WHERE id='upgrade-doc' AND tenant_id=1").Scan(&count))
	require.EqualValues(t, 1, count)
	for _, table := range []string{
		"knowledge_base_trash_records", "knowledge_base_trash_documents",
		"knowledge_base_personal_recovery_grants", "knowledge_base_recovery_attempts",
	} {
		var exists int
		require.NoError(t, sqlDB.QueryRow(
			"SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?",
			table).Scan(&exists))
		require.Equal(t, 1, exists, table)
	}
	// The upgraded schema installs the document insert guard against retained containers.
	now := time.Now().UTC()
	_, err = sqlDB.Exec(round2InsertGrant, "g-up", 1, "personal-kb", "owner-u", now,
		fmt.Sprintf("%064x", 1), fmt.Sprintf("%064x", 2), 0, now)
	require.NoError(t, err)
	_, err = sqlDB.Exec(round2InsertTrashRecord,
		"r-up", 1, "personal-kb", "owner-u", "op-up", "hash", "",
		"g-up", now, now, 0, "[]", "digest", "{}", now)
	require.NoError(t, err)
	_, err = sqlDB.Exec(round2InsertKnowledge, "late-doc", 1, "personal-kb", "Late", "late.txt")
	require.Error(t, err, "upgraded guard must reject new active rows in a retained container")
}

func ctxForPersonalKBRound2() context.Context {
	ctx := types.WithPrincipal(
		types.WithCaller(
			context.Background(),
			types.Caller{UserID: "owner-u", TenantID: 1, Role: types.TenantRoleOwner},
		),
		types.Principal{Type: types.PrincipalWebUser, ID: "owner-u"},
	)
	return types.WithExecutionTenant(ctx, 1)
}

func sqliteMigrationNumbers(t *testing.T, root string) []int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, "migrations", "sqlite"))
	require.NoError(t, err)
	seen := map[int]bool{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".up.sql") {
			continue
		}
		prefix, _, ok := strings.Cut(entry.Name(), "_")
		if !ok {
			continue
		}
		n, convErr := strconv.Atoi(prefix)
		require.NoError(t, convErr)
		seen[n] = true
	}
	out := make([]int, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Ints(out)
	return out
}
