package repository

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/testutil/syncdb"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func assetWorkspaceSnapshotFixture(t *testing.T) (*gorm.DB, *types.FeishuPersonalImport, *types.FeishuPersonalAttempt) {
	t.Helper()
	t.Setenv("FEISHU_PERSONAL_WORKSPACE_IMPORT_SNAPSHOTS", "1")
	db := syncdb.Open(t, "postgres")
	for _, statement := range []string{
		`CREATE TABLE tenants(id bigint PRIMARY KEY,status text,deleted_at timestamptz)`,
		`CREATE TABLE knowledge_bases(id text PRIMARY KEY,tenant_id bigint,deleted_at timestamptz)`,
		`CREATE TABLE knowledges(id text PRIMARY KEY,tenant_id bigint,knowledge_base_id text,channel text,
file_path text,file_size bigint,parse_status text,metadata jsonb,deleted_at timestamptz)`,
		`CREATE TABLE knowledge_asset_lifecycles(tenant_id bigint,knowledge_id text,state text,version bigint)`,
		`CREATE TABLE knowledge_trash_records(id text,tenant_id bigint,knowledge_id text)`,
		`INSERT INTO tenants VALUES(1,'active',NULL)`,
		`INSERT INTO knowledge_bases(id,tenant_id) VALUES('kb',1)`,
	} {
		require.NoError(t, db.Exec(statement).Error)
	}
	require.NoError(t, db.AutoMigrate(&types.StoredResource{}, &types.ResourceBinding{}, &types.TaskPendingOp{}))
	manifest := strings.Repeat("a", 64)
	m := &types.FeishuPersonalImport{
		ID: "import", AuthMode: string(types.FeishuUserOAuth),
		KnowledgeID: "a", KBID: "kb", SourceModified: "revision", Status: "processing",
	}
	a := &types.FeishuPersonalAttempt{
		ID: "attempt", ImportID: m.ID, AuthMode: types.FeishuUserOAuth,
		GrantEpoch: "synthetic-epoch", CandidateVersionID: "candidate", LogicalKnowledgeID: "a",
		Revision: "revision", ManifestHash: manifest, ManifestSize: 7, Status: "processing", CallerTenantID: 1,
	}
	handle := strings.Repeat("r", types.ResourceHandleLength)
	metadata, err := json.Marshal(map[string]string{
		"feishu_mvp_attempt": a.ID, "feishu_manifest_sha256": manifest,
	})
	require.NoError(t, err)
	require.NoError(t, db.Exec(`INSERT INTO knowledges
(id,tenant_id,knowledge_base_id,channel,file_path,file_size,parse_status,metadata)
VALUES('a',1,'kb','feishu_personal',?,7,'processing',?::jsonb)`,
		types.BuildResourcePath(handle), string(metadata)).Error)
	file := &types.StoredResource{
		ID: "file", Handle: handle, TenantID: 1, Provider: "local",
		PhysicalPath: "retained-copy", LocationHash: strings.Repeat("b", 64), ContentHash: manifest, Size: 7,
		Lifecycle: types.ResourceLifecyclePersistent, State: types.ResourceStateActive,
	}
	require.NoError(t, db.Create(file).Error)
	require.NoError(t, db.Create(&types.ResourceBinding{
		ResourceID: file.ID, TenantID: 1,
		OwnerType: types.ResourceOwnerKnowledge, OwnerID: "a", Relation: types.ResourceRelationSourceFile,
	}).Error)
	dispatch, err := json.Marshal(types.KnowledgeDispatch{
		PayloadVersion: 3, AttemptID: a.ID, Revision: a.Revision,
		Task: types.DocumentProcessPayload{
			TenantID: 1, KnowledgeID: "a", KnowledgeBaseID: "kb", Attempt: 1,
			PersonalAttemptID: a.ID, FirstCreate: true, CandidateVersionID: a.CandidateVersionID,
		},
	})
	require.NoError(t, err)
	require.NoError(t, db.Create(&types.TaskPendingOp{
		TenantID: 1, TaskType: types.TypeDocumentProcess,
		Scope: types.KnowledgeDispatchScope, ScopeID: "a", DedupKey: a.ID, Op: "pending", Payload: dispatch,
	}).Error)
	guarded, err := types.EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	return guarded, m, a
}

func TestAssetWorkspaceSnapshotLocksTenantThenKBThenDocument(t *testing.T) {
	db, m, a := assetWorkspaceSnapshotFixture(t)
	var locked []string
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("asset_workspace_parent_order",
		func(tx *gorm.DB) {
			sql := tx.Statement.SQL.String()
			if !strings.Contains(sql, "FOR SHARE") {
				return
			}
			switch {
			case strings.Contains(sql, "FROM tenants"):
				locked = append(locked, "tenant")
			case strings.Contains(sql, "FROM knowledge_bases"):
				locked = append(locked, "kb")
			case strings.Contains(sql, "FROM knowledges k"):
				locked = append(locked, "knowledge")
				require.Contains(t, sql, "FOR SHARE OF k")
				require.NotContains(t, sql, "FOR SHARE OF k,t,b")
			}
		}))
	t.Cleanup(func() { _ = db.Callback().Row().Remove("asset_workspace_parent_order") })
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		accepted, err := CheckWorkspaceImportSnapshot(context.Background(), tx, m, a, true)
		require.True(t, accepted, "the current registered export must remain supported")
		return err
	}))
	require.Equal(t, []string{"tenant", "kb", "knowledge"}, locked)
}

func TestAssetWorkspaceSnapshotRetainsParentAndManifestGuards(t *testing.T) {
	for _, mutation := range []string{"tenant", "kb", "manifest", "file", "owner", "dispatch"} {
		t.Run(mutation, func(t *testing.T) {
			db, m, a := assetWorkspaceSnapshotFixture(t)
			statement := map[string]string{
				"tenant":   "UPDATE tenants SET status='disabled' WHERE id=1",
				"kb":       "UPDATE knowledge_bases SET tenant_id=2 WHERE id='kb'",
				"manifest": `UPDATE knowledges SET metadata='{}'::jsonb WHERE id='a'`,
				"file":     "UPDATE resources SET provider='remote' WHERE id='file'",
				"owner":    "UPDATE resource_bindings SET owner_id='another-document' WHERE resource_id='file'",
				"dispatch": `UPDATE task_pending_ops SET payload='{}'::jsonb`,
			}[mutation]
			require.NoError(t, db.Exec(statement).Error)
			err := db.Transaction(func(tx *gorm.DB) error {
				accepted, err := CheckWorkspaceImportSnapshot(context.Background(), tx, m, a, true)
				require.False(t, accepted)
				return err
			})
			if mutation == "tenant" || mutation == "kb" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrPersonalIdentity)
			}
		})
	}
}
