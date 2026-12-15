package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/testutil/syncdb"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func assetOrdinaryFailureFixture(t *testing.T) (*gorm.DB, *types.TaskPendingOp) {
	t.Helper()
	db := syncdb.Open(t, "postgres")
	for _, statement := range []string{
		`CREATE TABLE knowledge_bases(id text PRIMARY KEY,tenant_id bigint,deleted_at timestamptz)`,
		`CREATE TABLE knowledges(id text PRIMARY KEY,tenant_id bigint,knowledge_base_id text,
channel text,type text,file_path text,parse_status text,metadata text,error_message text,
updated_at timestamptz,deleted_at timestamptz)`,
		`CREATE TABLE knowledge_asset_lifecycles(tenant_id bigint,knowledge_id text,state text,version bigint)`,
		`CREATE TABLE knowledge_processing_spans(knowledge_id text,attempt integer)`,
		`CREATE TABLE feishu_legacy_resources(knowledge_id text)`,
		`CREATE TABLE feishu_personal_resources(logical_knowledge_id text)`,
		`CREATE TABLE feishu_private_kbs(kb_id text)`,
		`INSERT INTO knowledge_bases(id,tenant_id) VALUES('kb',1),('destination',1)`,
		`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,channel,type,file_path,parse_status,metadata)
VALUES('a',1,'kb','web','file','retained.docx','processing','{}')`,
		`INSERT INTO knowledge_processing_spans VALUES('a',1)`,
	} {
		require.NoError(t, db.Exec(statement).Error)
	}
	require.NoError(t, db.AutoMigrate(&types.TaskPendingOp{}))
	plan := types.OrdinaryEmbeddingPlan{
		Version: 1, Dimension: 3, BatchAttempts: 4, LeaseToken: "synthetic-lease",
		Task:        types.DocumentProcessPayload{TenantID: 1, KnowledgeID: "a", KnowledgeBaseID: "kb", Attempt: 1},
		SourceStamp: strings.Repeat("a", 64), ConfigStamp: strings.Repeat("b", 64), KBStamp: strings.Repeat("c", 64),
	}
	for i := range 1000 {
		plan.Inputs = append(plan.Inputs, types.OrdinaryEmbeddingInput{
			ChunkID: fmt.Sprintf("chunk-%d", i), SHA256: strings.Repeat("d", 64),
		})
	}
	encoded, err := json.Marshal(plan)
	require.NoError(t, err)
	op := &types.TaskPendingOp{
		TenantID: 1, TaskType: types.TypeDocumentProcess,
		Scope: types.OrdinaryEmbeddingScope, ScopeID: "a", DedupKey: "1", Op: "pending", Payload: encoded,
	}
	require.NoError(t, db.Create(op).Error)
	db, err = types.EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	return db, op
}

func TestAssetOrdinaryFailureCallbackLocksParentsBeforeDocumentAgainstTrash(t *testing.T) {
	for _, method := range []string{"release", "reject"} {
		t.Run(method, func(t *testing.T) {
			db, op := assetOrdinaryFailureFixture(t)
			ctx, cancel := context.WithTimeout(types.WithExecutionTenant(context.Background(), 1), 8*time.Second)
			defer cancel()
			ctx = context.WithValue(ctx, ordinaryParentLockProbeKey{}, true)
			attempted := make(chan struct{})
			var once sync.Once
			require.NoError(t, db.Callback().Row().Before("gorm:row").Register("asset_failure_parent_probe",
				func(tx *gorm.DB) {
					if tx.Statement.Context.Value(ordinaryParentLockProbeKey{}) == true &&
						strings.Contains(tx.Statement.SQL.String(), "FROM knowledge_bases") &&
						strings.Contains(tx.Statement.SQL.String(), "FOR UPDATE") {
						once.Do(func() { close(attempted) })
					}
				}))
			t.Cleanup(func() { _ = db.Callback().Row().Remove("asset_failure_parent_probe") })
			trash := db.Begin()
			require.NoError(t, trash.Error)
			defer func() { _ = trash.Rollback().Error }()
			require.NoError(t, trash.Exec("SELECT id FROM knowledge_bases WHERE id='kb' FOR UPDATE").Error)
			done := make(chan error, 1)
			go func() {
				store := &OrdinaryEmbeddingStore{db: db}
				if method == "release" {
					done <- store.Release(ctx, op.ID, 1, 0, "synthetic-lease", true)
				} else {
					done <- store.Reject(ctx, op.ID, 1, 0)
				}
			}()
			t.Cleanup(func() {
				cancel()
				_ = trash.Rollback().Error
				select {
				case <-done:
				case <-time.After(9 * time.Second):
					t.Error("ordinary failure callback did not stop")
				}
			})
			select {
			case <-attempted:
			case err := <-done:
				done <- err
				t.Fatalf("failure callback did not reach its parent lock: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			require.NoError(t, trash.Exec("SELECT id FROM knowledges WHERE id='a' FOR UPDATE NOWAIT").Error,
				"the waiting failure callback must not already hold the document")
			require.NoError(t, trash.Exec("UPDATE knowledges SET deleted_at=NOW() WHERE id='a'").Error)
			require.NoError(t, trash.Exec("INSERT INTO knowledge_asset_lifecycles VALUES(1,'a','trashed',1)").Error)
			require.NoError(t, trash.Commit().Error)
			select {
			case err := <-done:
				done <- err
				require.NoError(t, err, "a superseded callback must preserve attention persistence")
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var current types.TaskPendingOp
			require.NoError(t, db.First(&current, op.ID).Error)
			require.Equal(t, "attention", current.Op)
			var status string
			require.NoError(t, db.Raw("SELECT parse_status FROM knowledges WHERE id='a'").Scan(&status).Error)
			require.Equal(t, types.ParseStatusProcessing, status)
		})
	}
}

func TestAssetOrdinaryRoutingRaceIsPermanentChange(t *testing.T) {
	for _, mutation := range []string{"move", "trash"} {
		t.Run(mutation, func(t *testing.T) {
			db, _ := assetOrdinaryFailureFixture(t)
			var once sync.Once
			var mutationErr error
			require.NoError(t, db.Callback().Row().Before("gorm:row").Register("asset_ordinary_route_race",
				func(tx *gorm.DB) {
					if strings.Contains(tx.Statement.SQL.String(), "FROM knowledge_bases") &&
						strings.Contains(tx.Statement.SQL.String(), "FOR UPDATE") {
						once.Do(func() {
							query := "UPDATE knowledges SET knowledge_base_id='destination' WHERE id='a'"
							if mutation == "trash" {
								query = "UPDATE knowledges SET deleted_at=NOW() WHERE id='a'"
							}
							mutationErr = db.Exec(query).Error
						})
					}
				}))
			t.Cleanup(func() { _ = db.Callback().Row().Remove("asset_ordinary_route_race") })
			err := db.Transaction(func(tx *gorm.DB) error {
				_, _, err := ordinaryKnowledge(tx, 1, "a", 1)
				return err
			})
			require.NoError(t, mutationErr)
			require.ErrorIs(t, err, ErrOrdinaryEmbeddingChanged)
			require.NotErrorIs(t, err, types.ErrAssetTaskSuperseded)
		})
	}
}

func TestAssetOrdinaryFailurePreservesNewAttemptAndMarksCurrentAttempt(t *testing.T) {
	for _, latest := range []int{1, 2} {
		t.Run(fmt.Sprint(latest), func(t *testing.T) {
			db, op := assetOrdinaryFailureFixture(t)
			if latest == 2 {
				require.NoError(t, db.Exec("INSERT INTO knowledge_processing_spans VALUES('a',2)").Error)
			}
			require.NoError(t, (&OrdinaryEmbeddingStore{db: db}).Release(context.Background(),
				op.ID, 1, 0, "synthetic-lease", true))
			var status string
			require.NoError(t, db.Raw("SELECT parse_status FROM knowledges WHERE id='a'").Scan(&status).Error)
			if latest == 1 {
				require.Equal(t, types.ParseStatusFailed, status)
			} else {
				require.Equal(t, types.ParseStatusProcessing, status)
			}
		})
	}
}

func TestAssetOrdinarySupersededFailureKeepsAttentionWithoutFailingRestoredRun(t *testing.T) {
	db, op := assetOrdinaryFailureFixture(t)
	require.NoError(t, db.Exec("INSERT INTO knowledge_asset_lifecycles VALUES(1,'a','active',2)").Error)
	ctx := types.WithAssetTaskFence(types.WithExecutionTenant(context.Background(), 1), "a", 0)
	require.NoError(t, (&OrdinaryEmbeddingStore{db: db}).Release(ctx, op.ID, 1, 0, "synthetic-lease", true))
	var current types.TaskPendingOp
	require.NoError(t, db.First(&current, op.ID).Error)
	require.Equal(t, "attention", current.Op)
	var status string
	require.NoError(t, db.Raw("SELECT parse_status FROM knowledges WHERE id='a'").Scan(&status).Error)
	require.Equal(t, types.ParseStatusProcessing, status)
}
