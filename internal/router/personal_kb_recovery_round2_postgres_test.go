package router

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/testutil/feishulegacy"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/golang-migrate/migrate/v4"
	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Raw *sql.DB (pgx stdlib) does not rewrite '?' placeholders like GORM.
// The upgrade test executes its own fixture SQL directly, so use $N there.
const round2InsertKnowledgePG = "INSERT INTO knowledges " +
	"(id,tenant_id,knowledge_base_id,type,title,source,file_name,parse_status," +
	"enable_status,channel,metadata,created_at,updated_at) VALUES " +
	"($1,$2,$3,'file',$4,'manual',$5,'completed','enabled','web','{}'," +
	"CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)"

const round2InsertGrantPG = "INSERT INTO knowledge_base_personal_recovery_grants " +
	"(id,tenant_id,knowledge_base_id,owner_id,kb_updated_at,qualification_digest," +
	"manifest_digest,document_count,issued_at) " +
	"VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)"

const round2InsertTrashRecordPG = "INSERT INTO knowledge_base_trash_records " +
	"(id,tenant_id,knowledge_base_id,actor_id,operation_id,request_hash,reason,status," +
	"grant_id,kb_updated_at,trashed_at,document_count,manifest,manifest_digest," +
	"snapshot,created_at) " +
	"VALUES ($1,$2,$3,$4,$5,$6,$7,'trashed',$8,$9,$10,$11,$12,$13,$14,$15)"

func insertPersonalKBDocPG(t *testing.T, db *gorm.DB, id, kbID string) {
	t.Helper()
	require.NoError(t, db.Exec(round2InsertKnowledge, id, 1, kbID, "Doc", id+".txt").Error)
}

const round2InsertModelPG = "INSERT INTO models " +
	"(id,tenant_id,name,display_name,type,source,parameters,status,deleted_at) " +
	"VALUES (?,?,?,?,'Embedding','local','{}'::jsonb,?,?)"

func insertPersonalKBModelPG(t *testing.T, db *gorm.DB, id, status string, deleted bool) {
	t.Helper()
	var deletedAt any
	if deleted {
		deletedAt = time.Now().UTC()
	}
	require.NoError(t, db.Exec(round2InsertModelPG, id, 1, id, id, status, deletedAt).Error)
}

func bindPersonalKBEmbeddingModelPG(t *testing.T, db *gorm.DB, docID, modelID string) {
	t.Helper()
	require.NoError(t, db.Exec("UPDATE knowledge_bases SET embedding_model_id=? WHERE id='personal-kb'", modelID).Error)
	require.NoError(t, db.Exec("UPDATE knowledges SET embedding_model_id=? WHERE id=?", modelID, docID).Error)
}

func assertZeroPersonalKBTrashWritesPG(t *testing.T, db *gorm.DB) {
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

func TestPersonalKBRejectsUnusableEmbeddingModelPostgres(t *testing.T) {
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
			svc, db, ctx, doc, _ := personalKBPostgresFixture(t)
			insertPersonalKBModelPG(t, db, "model-bad", tc.status, tc.deleted)
			if tc.mixedWithOK {
				insertPersonalKBModelPG(t, db, "model-good", string(types.ModelStatusActive), false)
				bindPersonalKBEmbeddingModelPG(t, db, doc.ID, "model-good")
				insertPersonalKBDocPG(t, db, "pg-second-doc", "personal-kb")
				require.NoError(t, db.Exec(
					"UPDATE knowledges SET embedding_model_id='model-bad' WHERE id='pg-second-doc'").Error)
			} else {
				bindPersonalKBEmbeddingModelPG(t, db, doc.ID, "model-bad")
			}
			_, err := svc.PersonalKBTrash(ctx, service.PersonalKBTrashRequest{
				KnowledgeBaseID: "personal-kb", OperationID: "pg-model-" + tc.name,
			})
			require.ErrorIs(t, err,
				assetlifecycle.RejectPersonalKB(assetlifecycle.KBReasonEmbeddingModelUnavailable))
			assertZeroPersonalKBTrashWritesPG(t, db)
			var kb struct{ DeletedAt *time.Time }
			require.NoError(t, db.Raw(
				"SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
			require.Nil(t, kb.DeletedAt)
			var deletedDocs int64
			require.NoError(t, db.Table("knowledges").Where(
				"tenant_id=1 AND knowledge_base_id='personal-kb' AND deleted_at IS NOT NULL").
				Count(&deletedDocs).Error)
			require.Zero(t, deletedDocs)
		})
	}
}

func TestPersonalKBActiveEmbeddingModelRoundTripPostgres(t *testing.T) {
	svc, db, ctx, doc, _ := personalKBPostgresFixture(t)
	insertPersonalKBModelPG(t, db, "model-ok", string(types.ModelStatusActive), false)
	bindPersonalKBEmbeddingModelPG(t, db, doc.ID, "model-ok")
	result, err := svc.PersonalKBTrash(ctx, service.PersonalKBTrashRequest{
		KnowledgeBaseID: "personal-kb", OperationID: "pg-active-model",
	})
	require.NoError(t, err)
	require.Equal(t, "trashed", result.Status)
	restored, err := svc.PersonalKBRestore(ctx, service.PersonalKBRestoreRequest{
		RecordID: result.RecordID, OperationID: "pg-restore-active-model",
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

type personalKBModelRaceKey struct{}

func TestPersonalKBModelBecomesUnusableAfterPreflightPostgres(t *testing.T) {
	svc, db, ctx, doc, _ := personalKBPostgresFixture(t)
	insertPersonalKBModelPG(t, db, "model-race", string(types.ModelStatusActive), false)
	bindPersonalKBEmbeddingModelPG(t, db, doc.ID, "model-race")
	var captures int32
	ctx = context.WithValue(ctx, personalKBModelRaceKey{}, true)
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register(
		"test:personal_kb_pg_model_race", func(tx *gorm.DB) {
			if tx.Statement.Context.Value(personalKBModelRaceKey{}) != true ||
				tx.Statement.Table != "models" {
				return
			}
			if atomic.AddInt32(&captures, 1) != 2 {
				return
			}
			if err := db.WithContext(context.Background()).Exec(
				"UPDATE models SET status=? WHERE id=?",
				string(types.ModelStatusDownloadFailed), "model-race").Error; err != nil {
				_ = tx.AddError(err)
			}
		}))
	t.Cleanup(func() { _ = db.Callback().Query().Remove("test:personal_kb_pg_model_race") })
	_, err := svc.PersonalKBTrash(ctx, service.PersonalKBTrashRequest{
		KnowledgeBaseID: "personal-kb", OperationID: "pg-model-race",
	})
	require.ErrorIs(t, err,
		assetlifecycle.RejectPersonalKB(assetlifecycle.KBReasonEmbeddingModelUnavailable))
	require.GreaterOrEqual(t, atomic.LoadInt32(&captures), int32(2))
	assertZeroPersonalKBTrashWritesPG(t, db)
	var model struct{ Status string }
	require.NoError(t, db.Raw("SELECT status FROM models WHERE id='model-race'").Scan(&model).Error)
	require.Equal(t, string(types.ModelStatusDownloadFailed), model.Status)
	var kb struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw(
		"SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
	require.Nil(t, kb.DeletedAt)
}

func TestPersonalKBTrashAccepts200DocumentsAndRestoresPostgres(t *testing.T) {
	svc, db, ctx, _, _ := personalKBPostgresFixture(t)
	for i := 0; i < 199; i++ {
		insertPersonalKBExtraDoc(t, db, fmt.Sprintf("extra-doc-%03d", i))
	}
	result, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "pg-200"},
	)
	require.NoError(t, err)
	require.Equal(t, 200, result.DocumentCount)
	var links int64
	require.NoError(t, db.Table("knowledge_base_trash_documents").
		Where("base_trash_record_id=?", result.RecordID).Count(&links).Error)
	require.EqualValues(t, 200, links)
	restored, err := svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{RecordID: result.RecordID, OperationID: "pg-restore-200"},
	)
	require.NoError(t, err)
	require.Equal(t, "restored", restored.Status)
	var active int64
	require.NoError(t, db.Table("knowledges").
		Where("tenant_id=1 AND knowledge_base_id='personal-kb' AND deleted_at IS NULL").
		Count(&active).Error)
	require.EqualValues(t, 200, active)
}

func TestPersonalKBRejectsNonRecoverableDocumentsPostgres(t *testing.T) {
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
			svc, db, ctx, doc, _ := personalKBPostgresFixture(t)
			target := doc.ID
			if tc.mixedWithOK {
				target = "pg-second-doc"
				insertPersonalKBExtraDoc(t, db, target)
			}
			require.NoError(t, db.Exec(
				"UPDATE knowledges SET parse_status=?, pending_subtasks_count=? WHERE id=?",
				tc.status, tc.pending, target).Error)
			_, err := svc.PersonalKBTrash(
				ctx,
				service.PersonalKBTrashRequest{
					KnowledgeBaseID: "personal-kb", OperationID: "pg-nonrecoverable-" + tc.name,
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

func TestPersonalKBDocumentGuardsBlockNewActiveRowsPostgres(t *testing.T) {
	svc, db, ctx, _, _ := personalKBPostgresFixture(t)
	require.NoError(t, db.Exec("INSERT INTO knowledge_bases "+
		"(id,name,tenant_id,creator_id,embedding_model_id,summary_model_id,type) VALUES "+
		"('other-kb','Other',1,'owner-u','','','document')").Error)
	insertPersonalKBDocPG(t, db, "other-doc", "other-kb")
	result, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "pg-db-guard"},
	)
	require.NoError(t, err)
	// Direct INSERT into the retained personal KB is rejected by the DB trigger.
	err = db.Exec(round2InsertKnowledge, "late-doc", 1, "personal-kb", "Late", "late.txt").Error
	require.Error(t, err, "insert into retained personal KB must be blocked")
	// Moving an existing document from another KB into the retained container is blocked.
	err = db.Exec("UPDATE knowledges SET knowledge_base_id='personal-kb' WHERE id='other-doc'").Error
	require.Error(t, err, "moving a document into the retained container must be blocked")
	restored, err := svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{RecordID: result.RecordID, OperationID: "pg-restore-db-guard"},
	)
	require.NoError(t, err)
	require.Equal(t, "restored", restored.Status)
	require.NoError(t, db.Exec(round2InsertKnowledge,
		"after-restore", 1, "personal-kb", "After", "after.txt").Error)
}

func TestPersonalKBAdminWindowRestorePostgres(t *testing.T) {
	svc, db, _, doc, _ := personalKBPostgresFixture(t)
	require.NoError(t, db.Exec("INSERT INTO users "+
		"(id,username,email,password_hash,tenant_id,is_active,is_system_admin) VALUES "+
		"('admin-u','admin','admin@example.invalid','synthetic',2,true,true)").Error)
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
		service.PersonalKBRestoreRequest{RecordID: "admin-record", OperationID: "pg-owner-expired"},
	)
	require.ErrorIs(t, err, assetlifecycle.ErrPersonalKBRestoreWindow)

	adminCtx := types.WithPrincipal(
		types.WithCaller(
			context.Background(), types.Caller{UserID: "admin-u", TenantID: 2, Role: types.TenantRoleOwner},
		),
		types.Principal{Type: types.PrincipalWebUser, ID: "admin-u"},
	)
	adminCtx = types.WithExecutionTenant(adminCtx, 2)
	require.NoError(t, db.Exec("UPDATE users SET is_system_admin=false WHERE id='admin-u'").Error)
	_, err = svc.PersonalKBRestore(
		adminCtx,
		service.PersonalKBRestoreRequest{RecordID: "admin-record", OperationID: "pg-admin-revoked"},
	)
	require.ErrorIs(t, err, assetlifecycle.ErrPersonalKBRestoreWindow)
	var kb struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw(
		"SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
	require.NotNil(t, kb.DeletedAt)
	require.NoError(t, db.Exec("UPDATE users SET is_system_admin=true WHERE id='admin-u'").Error)
	restored, err := svc.PersonalKBRestore(
		adminCtx,
		service.PersonalKBRestoreRequest{RecordID: "admin-record", OperationID: "pg-admin-restore"},
	)
	require.NoError(t, err)
	require.Equal(t, "restored", restored.Status)
	var auditRole string
	require.NoError(t, db.Raw(
		"SELECT actor_role FROM audit_logs WHERE action='kb.restored' ORDER BY id DESC LIMIT 1").
		Scan(&auditRole).Error)
	require.Equal(t, "system_admin", auditRole)
}

func TestPersonalKBRecoveryAttemptImmutablePostgres(t *testing.T) {
	svc, db, ctx, _, _ := personalKBPostgresFixture(t)
	result, err := svc.PersonalKBTrash(
		ctx,
		service.PersonalKBTrashRequest{KnowledgeBaseID: "personal-kb", OperationID: "pg-attempt"},
	)
	require.NoError(t, err)
	_, err = svc.PersonalKBRestore(
		ctx,
		service.PersonalKBRestoreRequest{
			RecordID: result.RecordID, OperationID: "pg-restore-attempt",
		},
	)
	require.NoError(t, err)
	var count int64
	require.NoError(t, db.Table("knowledge_base_recovery_attempts").Count(&count).Error)
	require.EqualValues(t, 1, count)
	err = db.Exec("UPDATE knowledge_base_recovery_attempts SET outcome='failed'").Error
	require.Error(t, err, "PG recovery attempts must be immutable")
	err = db.Exec("DELETE FROM knowledge_base_recovery_attempts").Error
	require.Error(t, err, "PG recovery attempts must be retained")
}

// waitPGBlockedBy proves a real PostgreSQL backend is waiting on a row/tuple
// lock held by blockerPID before the test releases that lock.
func waitPGBlockedBy(t *testing.T, db *gorm.DB, blockerPID int, fragment string) int {
	t.Helper()
	var pid int
	require.Eventually(t, func() bool {
		pid = 0
		err := db.Raw(`SELECT pid FROM pg_stat_activity
WHERE datname=current_database() AND pid<>? AND wait_event_type='Lock'
  AND ? = ANY(pg_blocking_pids(pid)) AND query LIKE ? LIMIT 1`,
			blockerPID, blockerPID, "%"+fragment+"%").Scan(&pid).Error
		return err == nil && pid != 0
	}, 8*time.Second, 15*time.Millisecond,
		"backend must be observed waiting on lock held by pid %d (%s)", blockerPID, fragment)
	return pid
}

func personalKBTrashLikeWritesPostgres(t *testing.T, tx *gorm.DB, recordID string) {
	t.Helper()
	now := time.Now().UTC()
	require.NoError(t, tx.Exec("UPDATE knowledges SET deleted_at=? WHERE id='personal-doc'", now).Error)
	var kbUpdated time.Time
	require.NoError(t, tx.Raw(
		"SELECT updated_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kbUpdated).Error)
	digest, err := recycle.PersonalContainerManifestDigest(1, "personal-kb", "owner-u",
		[]recycle.Selection{})
	require.NoError(t, err)
	require.NoError(t, tx.Exec(round2InsertGrant, recordID+"-grant", 1, "personal-kb", "owner-u",
		kbUpdated, strings.Repeat("d", 64), digest, 1, now).Error)
	require.NoError(t, tx.Exec(round2InsertTrashRecord,
		recordID, 1, "personal-kb", "owner-u", recordID+"-op", "hash", "",
		recordID+"-grant", kbUpdated, now, 1, "[]", digest, "{}", now).Error)
	require.NoError(t, tx.Exec(
		"UPDATE knowledge_bases SET deleted_at=? WHERE id='personal-kb'", now).Error)
}

// TestPersonalKBParentLockSerializesInsertAndTrashPostgres proves the DB
// parent row lock serializes an ordinary document INSERT against container
// Trash on two real PostgreSQL connections. pg_stat_activity proves the INSERT
// reached the parent-lock wait strictly before the trash-like transaction
// commits; the trigger then sees the committed retained container.
func TestPersonalKBParentLockSerializesInsertAndTrashPostgres(t *testing.T) {
	_, db, _, _, _ := personalKBPostgresFixture(t)
	tx := db.Begin()
	require.NoError(t, tx.Error)
	t.Cleanup(func() { _ = tx.Rollback().Error })
	var parentPID int
	require.NoError(t, tx.Raw("SELECT pg_backend_pid()").Scan(&parentPID).Error)
	require.NoError(t, tx.Exec(
		"SELECT id FROM knowledge_bases WHERE id='personal-kb' AND tenant_id=1 FOR UPDATE").Error)
	insertDone := make(chan error, 1)
	go func() {
		insertDone <- db.Exec(round2InsertKnowledge,
			"race-doc", 1, "personal-kb", "Race", "race.txt").Error
	}()
	waitPGBlockedBy(t, db, parentPID, "INSERT INTO knowledges")
	personalKBTrashLikeWritesPostgres(t, tx, "race-record")
	require.NoError(t, tx.Commit().Error)
	require.Error(t, <-insertDone,
		"insert waiting on the parent lock must see the committed retained container")
	var active int64
	require.NoError(t, db.Table("knowledges").
		Where("tenant_id=1 AND knowledge_base_id='personal-kb' AND deleted_at IS NULL").
		Count(&active).Error)
	require.Zero(t, active, "no late active document may remain in the retained container")
	var container struct {
		DocumentCount int
	}
	require.NoError(t, db.Raw(
		"SELECT document_count FROM knowledge_base_trash_records WHERE id='race-record'").
		Scan(&container).Error)
	require.Equal(t, 1, container.DocumentCount)
}

// TestPersonalKBParentMoveLockSerializesTrashPostgres proves a cross-KB move
// reaches the destination parent-lock wait before the trash transaction commits
// and is then rejected by the retained-container guard without partial moves.
func TestPersonalKBParentMoveLockSerializesTrashPostgres(t *testing.T) {
	_, db, _, _, _ := personalKBPostgresFixture(t)
	require.NoError(t, db.Exec("INSERT INTO knowledge_bases "+
		"(id,name,tenant_id,creator_id,embedding_model_id,summary_model_id,type) VALUES "+
		"('other-kb','Other',1,'owner-u','','','document')").Error)
	insertPersonalKBDocPG(t, db, "other-doc", "other-kb")
	tx := db.Begin()
	require.NoError(t, tx.Error)
	t.Cleanup(func() { _ = tx.Rollback().Error })
	var parentPID int
	require.NoError(t, tx.Raw("SELECT pg_backend_pid()").Scan(&parentPID).Error)
	require.NoError(t, tx.Exec(
		"SELECT id FROM knowledge_bases WHERE id='personal-kb' AND tenant_id=1 FOR UPDATE").Error)
	moveDone := make(chan error, 1)
	go func() {
		moveDone <- db.Exec(
			"UPDATE knowledges SET knowledge_base_id='personal-kb' WHERE id='other-doc'").Error
	}()
	waitPGBlockedBy(t, db, parentPID, "UPDATE knowledges")
	personalKBTrashLikeWritesPostgres(t, tx, "race-move-record")
	require.NoError(t, tx.Commit().Error)
	require.Error(t, <-moveDone,
		"move waiting on the destination parent lock must observe the retained container")
	var moved struct {
		KnowledgeBaseID string
		DeletedAt       *time.Time
	}
	require.NoError(t, db.Raw(
		"SELECT knowledge_base_id,deleted_at FROM knowledges WHERE id='other-doc'").Scan(&moved).Error)
	require.Equal(t, "other-kb", moved.KnowledgeBaseID)
	require.Nil(t, moved.DeletedAt)
	var active int64
	require.NoError(t, db.Table("knowledges").
		Where("tenant_id=1 AND knowledge_base_id='personal-kb' AND deleted_at IS NULL").
		Count(&active).Error)
	require.Zero(t, active, "no moved active document may remain in the retained container")
}

// TestPersonalKBMoveVsTrashDeadlockRollsBackPostgres documents the actual lock
// order and availability (40P01) behavior: Trash's container qualification
// locks the parent KB row FOR UPDATE before locking documents FOR UPDATE; a
// concurrent cross-KB move UPDATE locks its document tuple and then its BEFORE
// trigger takes parent FOR SHARE locks. The two-connection schedule below makes
// that cycle deterministic through PostgreSQL's own wait reporting and asserts
// the deadlock victim rolls back with no partial writes.
func TestPersonalKBMoveVsTrashDeadlockRollsBackPostgres(t *testing.T) {
	_, db, _, _, _ := personalKBPostgresFixture(t)
	require.NoError(t, db.Exec("INSERT INTO knowledge_bases "+
		"(id,name,tenant_id,creator_id,embedding_model_id,summary_model_id,type) VALUES "+
		"('other-kb','Other',1,'owner-u','','','document')").Error)
	trashTx := db.Begin()
	require.NoError(t, trashTx.Error)
	moveTx := db.Begin()
	require.NoError(t, moveTx.Error)
	t.Cleanup(func() { _ = trashTx.Rollback().Error; _ = moveTx.Rollback().Error })
	// Connection A takes the parent container lock exactly as container Trash
	// qualification does before locking its documents.
	require.NoError(t, trashTx.Exec(
		"SELECT id FROM knowledge_bases WHERE id='personal-kb' AND tenant_id=1 FOR UPDATE").Error)
	var parentPID int
	require.NoError(t, trashTx.Raw("SELECT pg_backend_pid()").Scan(&parentPID).Error)
	// Connection B updates a document inside the parent; the BEFORE trigger
	// takes parent FOR SHARE locks, so it waits on A while owning its document tuple.
	moveDone := make(chan error, 1)
	go func() {
		moveDone <- moveTx.Exec(
			"UPDATE knowledges SET knowledge_base_id='other-kb' WHERE id='personal-doc'").Error
	}()
	waitPGBlockedBy(t, db, parentPID, "UPDATE knowledges")
	// Connection A now attempts its lifecycle document lock, which waits on B:
	// A(parent)->doc vs B(doc)->parent is a real PostgreSQL deadlock.
	trashDone := make(chan error, 1)
	go func() {
		trashDone <- trashTx.Exec(
			"SELECT id FROM knowledges WHERE id='personal-doc' AND tenant_id=1 FOR UPDATE").Error
	}()
	deadlock := func(err error) bool {
		var pgErr *pgconn.PgError
		return errors.As(err, &pgErr) && pgErr.Code == "40P01"
	}
	// PostgreSQL aborts one victim with SQLSTATE 40P01. Its transaction still
	// owns locks until the client ends it, so roll back whichever connection
	// returned first before accepting the other connection's result.
	first := make(chan struct {
		name string
		err  error
	}, 1)
	go func() {
		first <- struct {
			name string
			err  error
		}{"move", <-moveDone}
	}()
	go func() {
		first <- struct {
			name string
			err  error
		}{"trash", <-trashDone}
	}()
	var results []struct {
		name string
		err  error
	}
	select {
	case r := <-first:
		results = append(results, r)
		if r.name == "move" {
			_ = moveTx.Rollback().Error
		} else {
			_ = trashTx.Rollback().Error
		}
	case <-time.After(15 * time.Second):
		t.Fatal("PostgreSQL did not report the parent/document lock deadlock")
	}
	select {
	case r := <-first:
		results = append(results, r)
		if r.err == nil {
			// The unblocked winner may have executed its statement; roll it
			// back so the test leaves no committed partial move or trash.
			if r.name == "move" {
				_ = moveTx.Rollback().Error
			} else {
				_ = trashTx.Rollback().Error
			}
		}
	case <-time.After(15 * time.Second):
		t.Fatal("PostgreSQL did not resolve the parent/document lock deadlock")
	}
	var moveErr, trashErr error
	for _, r := range results {
		if r.name == "move" {
			moveErr = r.err
		} else {
			trashErr = r.err
		}
	}
	require.True(t, deadlock(moveErr) || deadlock(trashErr),
		"one transaction must be aborted with SQLSTATE 40P01: move=%v trash=%v", moveErr, trashErr)
	// Both connections rolled back: no partial move, deletion, grant, record or audit.
	var doc struct {
		KnowledgeBaseID string
		DeletedAt       *time.Time
	}
	require.NoError(t, db.Raw(
		"SELECT knowledge_base_id,deleted_at FROM knowledges WHERE id='personal-doc'").Scan(&doc).Error)
	require.Equal(t, "personal-kb", doc.KnowledgeBaseID)
	require.Nil(t, doc.DeletedAt)
	var kb struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw(
		"SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
	require.Nil(t, kb.DeletedAt)
	assertZeroPersonalKBTrashWritesPG(t, db)
}

type personalKBAdminPhaseKey struct{}

func personalKBAdminPhaseHookMatches(tx *gorm.DB, lockStrength string) bool {
	if tx.Statement.Context.Value(personalKBAdminPhaseKey{}) != true ||
		tx.Statement.Table != "users" {
		return false
	}
	lock, ok := tx.Statement.Clauses["FOR"].Expression.(clause.Locking)
	if !ok || !strings.EqualFold(string(lock.Strength), lockStrength) {
		return false
	}
	_, inTx := tx.Statement.ConnPool.(gorm.TxCommitter)
	return inTx
}

func setupPersonalKBAdminRestoreRecordPostgres(t *testing.T) (
	*service.AssetLifecycleService, *gorm.DB, context.Context,
) {
	t.Helper()
	svc, db, _, _, _ := personalKBPostgresFixture(t)
	require.NoError(t, db.Exec("INSERT INTO users "+
		"(id,username,email,password_hash,tenant_id,is_active,is_system_admin) VALUES "+
		"('admin-u','admin','admin@example.invalid','synthetic',2,true,true)").Error)
	require.NoError(t, db.Exec("DELETE FROM knowledges WHERE id='personal-doc'").Error)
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
		"revoke-grant", 1, "personal-kb", "owner-u", kbUpdated,
		strings.Repeat("c", 64), digest, 0, old).Error)
	snapshotJSON := fmt.Sprintf(
		"{\"base\":{\"tenant_id\":1,\"owner_id\":\"owner-u\",\"knowledge_base_id\":\"personal-kb\","+
			"\"creator_id\":\"owner-u\",\"type\":\"document\",\"private_owner_id\":\"\"},"+
			"\"documents\":[],\"kb_updated_at\":%q}",
		kbUpdated.UTC().Format(time.RFC3339Nano))
	require.NoError(t, db.Exec(round2InsertTrashRecord,
		"revoke-record", 1, "personal-kb", "owner-u", "old-revoke-op", "hash", "old",
		"revoke-grant", kbUpdated, old, 0, "[]", digest, snapshotJSON, old).Error)
	require.NoError(t, db.Exec(
		"UPDATE knowledge_bases SET deleted_at=? WHERE id='personal-kb'", old).Error)
	adminCtx := types.WithPrincipal(
		types.WithCaller(
			context.Background(), types.Caller{UserID: "admin-u", TenantID: 2, Role: types.TenantRoleOwner},
		),
		types.Principal{Type: types.PrincipalWebUser, ID: "admin-u"},
	)
	adminCtx = types.WithExecutionTenant(adminCtx, 2)
	return svc, db, adminCtx
}

// TestPersonalKBAdminRevocationCommitsBeforePhaseCPostgres blocks the real
// Phase C transaction immediately before its locked acting-admin authority
// read. A concurrent revocation commits first; release lets Phase C read the
// committed revoked state and refuse publication.
func TestPersonalKBAdminRevocationCommitsBeforePhaseCPostgres(t *testing.T) {
	svc, db, adminCtx := setupPersonalKBAdminRestoreRecordPostgres(t)
	adminCtx = context.WithValue(adminCtx, personalKBAdminPhaseKey{}, true)
	entered := make(chan struct{})
	release := make(chan struct{})
	var once, releaseOnce sync.Once
	releaseHook := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseHook)
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register(
		"test:personal_kb_admin_revoke_first", func(tx *gorm.DB) {
			if !personalKBAdminPhaseHookMatches(tx, "SHARE") {
				return
			}
			var status string
			clean := tx.Session(&gorm.Session{NewDB: true})
			if err := clean.Raw(
				"SELECT status FROM knowledge_base_trash_records WHERE id='revoke-record'").
				Scan(&status).Error; err != nil || status != "restoring" {
				return
			}
			once.Do(func() { close(entered) })
			<-release
		}))
	t.Cleanup(func() { _ = db.Callback().Query().Remove("test:personal_kb_admin_revoke_first") })
	restoreDone := make(chan error, 1)
	go func() {
		_, err := svc.PersonalKBRestore(adminCtx, service.PersonalKBRestoreRequest{
			RecordID: "revoke-record", OperationID: "pg-admin-revoke-first",
		})
		restoreDone <- err
	}()
	select {
	case <-entered:
	case err := <-restoreDone:
		releaseHook()
		t.Fatalf("restore ended before Phase C admin lock: %v", err)
	case <-time.After(10 * time.Second):
		releaseHook()
		t.Fatal("restore did not reach Phase C admin authority")
	}
	require.NoError(t, db.Exec(
		"UPDATE users SET is_system_admin=false WHERE id='admin-u'").Error)
	releaseHook()
	err := <-restoreDone
	require.ErrorIs(t, err, assetlifecycle.ErrPersonalKBRestoreWindow)
	require.ErrorIs(t, err, assetlifecycle.ErrPersonalKBRestoringIncomplete)
	var kb struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw(
		"SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
	require.NotNil(t, kb.DeletedAt, "revoked admin must not publish the hidden container")
	var container struct {
		Status     string
		RestoredAt *time.Time
	}
	require.NoError(t, db.Raw(
		"SELECT status,restored_at FROM knowledge_base_trash_records WHERE id='revoke-record'").
		Scan(&container).Error)
	require.Equal(t, "restoring", container.Status)
	require.Nil(t, container.RestoredAt)
	var restoredAudit int64
	require.NoError(t, db.Table("audit_logs").
		Where("action='kb.restored' AND target_id='personal-kb'").Count(&restoredAudit).Error)
	require.Zero(t, restoredAudit)
	var failedAttempts int64
	require.NoError(t, db.Table("knowledge_base_recovery_attempts").
		Where("base_trash_record_id='revoke-record' AND outcome='failed' AND reason_code='restore_failed'").
		Count(&failedAttempts).Error)
	require.EqualValues(t, 1, failedAttempts)
}

// TestPersonalKBAdminPublicationLockBlocksRevocationPostgres pauses Phase C
// immediately after it has acquired the acting-admin row FOR SHARE lock. A
// concurrent revocation must wait on that lock until publication commits.
func TestPersonalKBAdminPublicationLockBlocksRevocationPostgres(t *testing.T) {
	svc, db, adminCtx := setupPersonalKBAdminRestoreRecordPostgres(t)
	adminCtx = context.WithValue(adminCtx, personalKBAdminPhaseKey{}, true)
	locked := make(chan int, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseHook := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseHook)
	require.NoError(t, db.Callback().Query().After("gorm:query").Register(
		"test:personal_kb_admin_publish_holds", func(tx *gorm.DB) {
			if !personalKBAdminPhaseHookMatches(tx, "SHARE") {
				return
			}
			clean := tx.Session(&gorm.Session{NewDB: true})
			var status string
			if err := clean.Raw(
				"SELECT status FROM knowledge_base_trash_records WHERE id='revoke-record'").
				Scan(&status).Error; err != nil || status != "restoring" {
				return
			}
			var pid int
			if err := clean.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil || pid == 0 {
				_ = tx.AddError(fmt.Errorf("phase C backend pid unavailable: %v", err))
				return
			}
			select {
			case locked <- pid:
			default:
			}
			<-release
		}))
	t.Cleanup(func() { _ = db.Callback().Query().Remove("test:personal_kb_admin_publish_holds") })
	restoreDone := make(chan error, 1)
	go func() {
		_, err := svc.PersonalKBRestore(adminCtx, service.PersonalKBRestoreRequest{
			RecordID: "revoke-record", OperationID: "pg-admin-publish-holds",
		})
		restoreDone <- err
	}()
	var phaseCPID int
	select {
	case phaseCPID = <-locked:
	case err := <-restoreDone:
		releaseHook()
		t.Fatalf("restore ended before Phase C admin lock: %v", err)
	case <-time.After(10 * time.Second):
		releaseHook()
		t.Fatal("restore did not acquire Phase C admin lock")
	}
	revokeDone := make(chan error, 1)
	go func() {
		revokeDone <- db.Exec(
			"UPDATE users SET is_system_admin=false WHERE id='admin-u'").Error
	}()
	waitPGBlockedBy(t, db, phaseCPID, "UPDATE users")
	select {
	case err := <-revokeDone:
		releaseHook()
		t.Fatalf("revocation completed while publication lock was held: %v", err)
	default:
	}
	releaseHook()
	select {
	case err := <-restoreDone:
		require.NoError(t, err, "publication must complete with the authority it locked")
	case <-time.After(10 * time.Second):
		t.Fatal("restore did not finish after publication release")
	}
	select {
	case err := <-revokeDone:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("revocation did not finish after publication commit")
	}
	var kb struct{ DeletedAt *time.Time }
	require.NoError(t, db.Raw(
		"SELECT deleted_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kb).Error)
	require.Nil(t, kb.DeletedAt)
	var container struct {
		Status     string
		RestoredAt *time.Time
	}
	require.NoError(t, db.Raw(
		"SELECT status,restored_at FROM knowledge_base_trash_records WHERE id='revoke-record'").
		Scan(&container).Error)
	require.Equal(t, "restored", container.Status)
	require.NotNil(t, container.RestoredAt)
	var admin struct{ IsSystemAdmin bool }
	require.NoError(t, db.Raw(
		"SELECT is_system_admin FROM users WHERE id='admin-u'").Scan(&admin).Error)
	require.False(t, admin.IsSystemAdmin, "revocation applies after serialized publication")
}

// TestPersonalKBPostgres3073To3074Upgrade runs the real golang-migrate chain to
// the previous version, seeds data, then advances to the latest version.
func TestPersonalKBPostgres3073To3074Upgrade(t *testing.T) {
	dsn := feishuLegacyPrivateDSNForRound2(t)
	root, err := filepath.Abs("../..")
	require.NoError(t, err)
	t.Chdir(root)
	m, err := migrate.New("file://migrations/versioned", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	numbers := versionedMigrationNumbers(t, root)
	require.GreaterOrEqual(t, len(numbers), 2)
	previous := numbers[len(numbers)-2]
	latest := numbers[len(numbers)-1]
	require.NoError(t, m.Migrate(uint(previous)))
	sqlDB, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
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
	_, err = sqlDB.Exec(round2InsertKnowledgePG,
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
			"SELECT count(*) FROM information_schema.tables WHERE table_name=$1",
			table).Scan(&exists))
		require.Equal(t, 1, exists, table)
	}
	now := time.Now().UTC()
	_, err = sqlDB.Exec(round2InsertGrantPG, "g-up", 1, "personal-kb", "owner-u", now,
		strings.Repeat("a", 64), strings.Repeat("b", 64), 0, now)
	require.NoError(t, err)
	_, err = sqlDB.Exec(round2InsertTrashRecordPG,
		"r-up", 1, "personal-kb", "owner-u", "op-up", "hash", "",
		"g-up", now, now, 0, "[]", "digest", "{}", now)
	require.NoError(t, err)
	_, err = sqlDB.Exec(round2InsertKnowledgePG, "late-doc", 1, "personal-kb", "Late", "late.txt")
	require.Error(t, err, "upgraded PG guard must reject new active rows in a retained container")
}

func versionedMigrationNumbers(t *testing.T, root string) []int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, "migrations", "versioned"))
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

func feishuLegacyPrivateDSNForRound2(t *testing.T) string {
	t.Helper()
	if os.Getenv("REQUIRE_PERSONAL_KB_POSTGRES") == "1" && os.Getenv("FEISHU_LEGACY_TEST_DSN") == "" {
		t.Fatal("dedicated synthetic PostgreSQL DSN is required for the personal KB PostgreSQL suite")
	}
	return feishulegacy.PrivateDSN(t)
}
