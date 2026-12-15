package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/testutil/syncdb"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type assetIndexTaskOwnership struct{ calls int }

func (s *assetIndexTaskOwnership) StoreOwnedBy(ctx context.Context, _ string, tenant uint64) (bool, error) {
	s.calls++
	if actual, ok := types.TenantIDFromContext(ctx); !ok || actual != tenant {
		return false, types.ErrAssetTaskSuperseded
	}
	// Stop before external IO; reaching this existing store policy proves that
	// valid current work passed the real repository's generation admission.
	return false, nil
}

func TestAssetIndexDeleteAdmitsOnlyPersistedCurrentOwnersBeforeEngine(t *testing.T) {
	for _, name := range []string{"legacy", "restored_stale", "cross_tenant", "current", "current_zero"} {
		t.Run(name, func(t *testing.T) {
			db := syncdb.Open(t, "sqlite")
			for _, statement := range []string{
				`CREATE TABLE knowledges(id text,tenant_id bigint,knowledge_base_id text,
metadata text,deleted_at timestamp)`,
				`CREATE TABLE knowledge_asset_lifecycles(tenant_id bigint,knowledge_id text,state text,version bigint)`,
				`INSERT INTO knowledges VALUES('doc',1,'kb','{}',NULL)`,
			} {
				require.NoError(t, db.Exec(statement).Error)
			}
			if name != "current_zero" {
				require.NoError(t, db.Exec("INSERT INTO knowledge_asset_lifecycles VALUES(1,'doc','active',2)").Error)
			}
			guarded, err := types.EnableAssetLifecycleGuards(db)
			require.NoError(t, err)
			store := "synthetic-store"
			payload := types.IndexDeletePayload{
				TenantID: 1, KnowledgeBaseID: "kb", ChunkIDs: []string{"chunk"}, VectorStoreID: &store,
			}
			payload.DispatchKey = "asset-index-delete:" + name
			if name != "legacy" {
				proof := types.AssetTaskResource{TenantID: 1, KBID: "kb", ChunkIDs: []string{"chunk"}}
				if name == "current" {
					proof.Version = 2
				}
				if name == "cross_tenant" {
					proof.TenantID = 2
				}
				payload.Resources = map[string]types.AssetTaskResource{"doc": proof}
			}
			encoded, err := json.Marshal(payload)
			require.NoError(t, err)
			require.NoError(t, db.AutoMigrate(&types.TaskPendingOp{}))
			require.NoError(t, db.Create(&types.TaskPendingOp{
				TenantID: 1, TaskType: types.TypeIndexDelete,
				Scope: "asset_index_delete_v1", ScopeID: payload.DispatchKey, DedupKey: payload.DispatchKey,
				Op: "pending", Payload: encoded,
			}).Error)
			ownership := &assetIndexTaskOwnership{}
			svc := &knowledgeTagService{knowledgeRepo: repository.NewKnowledgeRepository(guarded), ownership: ownership}
			err = svc.ProcessIndexDelete(context.Background(), asynq.NewTask(types.TypeIndexDelete, encoded))
			if name == "current" || name == "current_zero" {
				require.ErrorIs(t, err, asynq.SkipRetry, "current work reaches the existing store policy")
				require.Equal(t, 1, ownership.calls)
			} else {
				require.NoError(t, err)
				require.Zero(t, ownership.calls, "stale and ownerless deliveries cannot reach any engine")
			}
			var intent types.TaskPendingOp
			require.NoError(t, db.Where("dedup_key=?", payload.DispatchKey).Take(&intent).Error)
			require.JSONEq(t, string(encoded), string(intent.Payload), "the original evidence must remain intact")
			if name == "current" || name == "current_zero" {
				require.Equal(t, "terminal", intent.Op, "permanent denial must never be recorded as cleanup success")
				require.Equal(t, 1, intent.FailCount)
			} else {
				require.Equal(t, "completed", intent.Op, "superseded cleanup is a successful no-op")
			}
			if name == "current" {
				require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=?", intent.ID).
					Updates(map[string]any{"op": "pending", "fail_count": 0}).Error)
				failure := errors.New("synthetic diagnostic storage failure")
				require.NoError(t, db.Callback().Update().Before("gorm:update").
					Register("asset_terminal_failure", func(tx *gorm.DB) { _ = tx.AddError(failure) }))
				err = svc.ProcessIndexDelete(context.Background(), asynq.NewTask(types.TypeIndexDelete, encoded))
				require.ErrorIs(t, err, failure)
				require.NotErrorIs(t, err, asynq.SkipRetry,
					"diagnostic persistence must retry before terminal settlement")
				require.NoError(t, db.Callback().Update().Remove("asset_terminal_failure"))
				require.NoError(t, db.First(&intent, intent.ID).Error)
				require.Equal(t, "pending", intent.Op)
				require.Zero(t, intent.FailCount)
				err = svc.ProcessIndexDelete(context.Background(), asynq.NewTask(types.TypeIndexDelete, encoded))
				require.ErrorIs(t, err, asynq.SkipRetry)
				require.NoError(t, db.First(&intent, intent.ID).Error)
				require.Equal(t, "terminal", intent.Op)
				require.Equal(t, 1, intent.FailCount)
				require.JSONEq(t, string(encoded), string(intent.Payload))
				completion := svc.knowledgeRepo.(interface {
					CompleteAssetIndexDispatch(context.Context, uint64, string) error
				})
				require.NoError(t, completion.CompleteAssetIndexDispatch(context.Background(), 1, payload.DispatchKey))
				require.NoError(t, db.First(&intent, intent.ID).Error)
				require.Equal(t, "terminal", intent.Op, "duplicate delivery must preserve the terminal diagnostic")
			}
		})
	}
}

type assetIndexRecoveryQueue struct {
	delivered map[string][]byte
	calls     map[string]int
	failure   error
}

func (q *assetIndexRecoveryQueue) Enqueue(task *asynq.Task, _ ...asynq.Option) (*asynq.TaskInfo, error) {
	var payload types.IndexDeletePayload
	if err := json.Unmarshal(task.Payload(), &payload); err != nil {
		return nil, err
	}
	key := payload.DispatchKey
	q.calls[key]++
	if key == "retry" && q.failure != nil {
		return nil, q.failure
	}
	if strings.HasPrefix(key, "exhausted-") || q.delivered[key] != nil {
		return nil, asynq.ErrTaskIDConflict
	}
	q.delivered[key] = append([]byte(nil), task.Payload()...)
	return &asynq.TaskInfo{ID: key}, nil
}

func TestAssetIndexOutboxPoisonAndExistingIDsCannotStarveLaterWork(t *testing.T) {
	db := syncdb.Open(t, "sqlite")
	require.NoError(t, db.AutoMigrate(&types.TaskPendingOp{}))
	var intents []types.TaskPendingOp
	for i := 0; i < 241; i++ {
		key := fmt.Sprintf("poison-%03d", i)
		encoded := []byte("null")
		if i >= 120 {
			key = fmt.Sprintf("exhausted-%03d", i)
			if i == 240 {
				key = "later-valid"
			}
			var err error
			encoded, err = json.Marshal(types.IndexDeletePayload{
				AssetTaskContext: types.AssetTaskContext{
					DispatchKey: key, Resources: map[string]types.AssetTaskResource{
						"doc": {TenantID: 1, KBID: "kb", ChunkIDs: []string{"chunk"}},
					},
				}, TenantID: 1, KnowledgeBaseID: "kb", ChunkIDs: []string{"chunk"},
			})
			require.NoError(t, err)
		}
		intents = append(intents, types.TaskPendingOp{
			TenantID: 1, TaskType: types.TypeIndexDelete,
			Scope: "asset_index_delete_v1", ScopeID: key, DedupKey: key, Op: "pending", Payload: encoded,
		})
	}
	require.NoError(t, db.CreateInBatches(&intents, 50).Error)
	queue := &assetIndexRecoveryQueue{delivered: map[string][]byte{}, calls: map[string]int{}}
	svc := &knowledgeService{repo: repository.NewKnowledgeRepository(db), task: queue}
	err := svc.recoverAssetIndexDispatches(context.Background())
	require.ErrorIs(t, err, types.ErrAssetTaskSuperseded, "poison diagnostics are reported")
	require.Equal(t, []byte(intents[240].Payload), queue.delivered["later-valid"], "delivery reuses persisted proof")
	require.Len(t, queue.calls, 121, "keyset pagination must pass both full preceding windows")
	var saved []types.TaskPendingOp
	require.NoError(t, db.Order("id").Find(&saved).Error)
	require.Len(t, saved, 241, "retain every historical intent")
	for i, row := range saved {
		require.JSONEq(t, string(intents[i].Payload), string(row.Payload))
		if i < 120 {
			require.Equal(t, "invalid", row.Op)
			require.Equal(t, 1, row.FailCount)
		} else {
			require.Equal(t, "pending", row.Op, "queue conflicts must not fabricate cleanup completion")
		}
	}
	require.NoError(t, svc.recoverAssetIndexDispatches(context.Background()),
		"diagnosed poison leaves the pending scan")
	var first types.TaskPendingOp
	require.NoError(t, db.First(&first, intents[0].ID).Error)
	require.Equal(t, 1, first.FailCount, "diagnostics survive retries without repeated invalid delivery")
	retry := intents[240]
	retry.ID, retry.ScopeID, retry.DedupKey = 0, "retry", "retry"
	var payload types.IndexDeletePayload
	require.NoError(t, json.Unmarshal(retry.Payload, &payload))
	payload.DispatchKey = "retry"
	retry.Payload, err = json.Marshal(payload)
	require.NoError(t, err)
	require.NoError(t, db.Create(&retry).Error)
	queue.failure = errors.New("synthetic queue dependency failure")
	require.ErrorIs(t, svc.recoverAssetIndexDispatches(context.Background()), queue.failure)
	var retained types.TaskPendingOp
	require.NoError(t, db.First(&retained, retry.ID).Error)
	require.Equal(t, "pending", retained.Op, "dependency failures remain retryable")
	require.JSONEq(t, string(retry.Payload), string(retained.Payload))
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, svc.recoverAssetIndexDispatches(canceled), context.Canceled)
	require.NoError(t, db.Migrator().DropTable(&types.TaskPendingOp{}))
	err = svc.recoverAssetIndexDispatches(context.Background())
	require.Error(t, err)
	require.NotErrorIs(t, err, types.ErrAssetTaskSuperseded, "unknown database failures must propagate")
}

func TestAssetReparseSecondInvalidItemPreservesFirstContent(t *testing.T) {
	f := newDocumentWriteFixture(t)
	require.NoError(t, f.db.Model(&types.Knowledge{}).Where("id=?", "doc").Updates(map[string]any{
		"type": "file", "file_name": "retained.txt", "file_path": "retained.txt",
		"parse_status": types.ParseStatusCompleted,
	}).Error)
	first, err := f.repo.GetKnowledgeByID(f.ctx, 7, "doc")
	require.NoError(t, err)
	require.NoError(t, f.svc.preflightReparseEngine(f.ctx, first, ResolveProcessConfig(f.kbs.values["kb"], nil)),
		"the first item must have a usable parser and reach cleanup if submitted")
	second := &types.Knowledge{
		ID: "second", TenantID: 7, KnowledgeBaseID: "kb",
		Type: "file", FilePath: "second.txt", FileName: "second.txt", ParseStatus: types.ParseStatusCompleted,
	}
	require.NoError(t, setTransferState(second, knowledgeTransferState{
		Operation: access.KBTransferMove, Phase: "moving",
	}))
	require.NoError(t, f.db.Create(second).Error)
	f.repo.writes = 0
	payload := types.KnowledgeListReparsePayload{
		TenantID: 7, KnowledgeBaseID: "kb", KnowledgeIDs: []string{"doc", "second"},
		Initiator: types.TaskInitiatorFromContext(f.ctx),
	}
	encoded, err := json.Marshal(payload)
	require.NoError(t, err)
	err = f.svc.ProcessKnowledgeListReparse(f.ctx, asynq.NewTask(types.TypeKnowledgeListReparse, encoded))
	require.ErrorIs(t, err, asynq.SkipRetry)
	require.Zero(t, f.repo.writes)
	require.Zero(t, f.chunkRepo.writes)
	require.Zero(t, f.graph.calls)
	require.Empty(t, f.tenants.adjustments)
	var content string
	require.NoError(t, f.db.Raw("SELECT content FROM chunks WHERE id='chunk' AND deleted_at IS NULL").
		Scan(&content).Error)
	require.Equal(t, "original", content)
}
