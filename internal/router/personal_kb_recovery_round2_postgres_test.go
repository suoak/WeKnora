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
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/testutil/feishulegacy"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/golang-migrate/migrate/v4"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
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

// TestPersonalKBParentLockSerializesInsertAndTrashPostgres proves the DB parent
// row lock serializes an ordinary document INSERT against container trash on
// two real PostgreSQL connections.
func TestPersonalKBParentLockSerializesInsertAndTrashPostgres(t *testing.T) {
	_, db, _, _, _ := personalKBPostgresFixture(t)
	tx := db.Begin()
	require.NoError(t, tx.Error)
	require.NoError(t, tx.Exec(
		"SELECT id FROM knowledge_bases WHERE id='personal-kb' AND tenant_id=1 FOR UPDATE").Error)
	insertDone := make(chan error, 1)
	go func() {
		insertDone <- db.Exec(round2InsertKnowledge,
			"race-doc", 1, "personal-kb", "Race", "race.txt").Error
	}()
	// Simulate the trash transaction fixing its manifest and soft-deleting the KB
	// while the insert waits on the parent row lock.
	now := time.Now().UTC()
	require.NoError(t, tx.Exec("UPDATE knowledges SET deleted_at=? WHERE id='personal-doc'", now).Error)
	var kbUpdated time.Time
	require.NoError(t, tx.Raw(
		"SELECT updated_at FROM knowledge_bases WHERE id='personal-kb'").Scan(&kbUpdated).Error)
	digest, err := recycle.PersonalContainerManifestDigest(1, "personal-kb", "owner-u",
		[]recycle.Selection{})
	require.NoError(t, err)
	require.NoError(t, tx.Exec(round2InsertGrant, "race-grant", 1, "personal-kb", "owner-u",
		kbUpdated, strings.Repeat("d", 64), digest, 1, now).Error)
	require.NoError(t, tx.Exec(round2InsertTrashRecord,
		"race-record", 1, "personal-kb", "owner-u", "race-op", "hash", "",
		"race-grant", kbUpdated, now, 1, "[]", digest, "{}", now).Error)
	require.NoError(t, tx.Exec(
		"UPDATE knowledge_bases SET deleted_at=? WHERE id='personal-kb'", now).Error)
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

// TestPersonalKBAdminRevocationSerializesFinalPublicationPostgres proves that
// revoking the acting system administrator on another connection serializes
// with Phase C publication through the admin row lock.
func TestPersonalKBAdminRevocationSerializesFinalPublicationPostgres(t *testing.T) {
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

	txAdmin := db.Begin()
	require.NoError(t, txAdmin.Error)
	require.NoError(t, txAdmin.Exec("SELECT id FROM users WHERE id='admin-u' FOR UPDATE").Error)
	adminCtx := types.WithPrincipal(
		types.WithCaller(
			context.Background(), types.Caller{UserID: "admin-u", TenantID: 2, Role: types.TenantRoleOwner},
		),
		types.Principal{Type: types.PrincipalWebUser, ID: "admin-u"},
	)
	adminCtx = types.WithExecutionTenant(adminCtx, 2)
	restoreDone := make(chan error, 1)
	go func() {
		_, restoreErr := svc.PersonalKBRestore(
			adminCtx,
			service.PersonalKBRestoreRequest{
				RecordID: "revoke-record", OperationID: "pg-admin-revoke-race",
			},
		)
		restoreDone <- restoreErr
	}()
	time.Sleep(300 * time.Millisecond)
	require.NoError(t, txAdmin.Exec(
		"UPDATE users SET is_system_admin=false WHERE id='admin-u'").Error)
	require.NoError(t, txAdmin.Commit().Error)
	require.Error(t, <-restoreDone,
		"recovery must fail after the acting admin loses authority")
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
	require.NotEqual(t, "restored", container.Status)
	require.Nil(t, container.RestoredAt)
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
