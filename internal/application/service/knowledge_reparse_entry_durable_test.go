package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/models/embedding"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/alicebob/miniredis/v2"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type reparseEntryCleanupStore interface {
	PrepareReparseCleanup(context.Context, *types.Knowledge, int, string) (*types.KnowledgeReparseCleanup, error)
	TransitionReparseCleanup(context.Context, *types.KnowledgeReparseCleanup, string, string) error
	SettleReparseCleanup(context.Context, *types.KnowledgeReparseCleanup, *types.Knowledge) error
}

type reparseEntryExecutionStore interface {
	ReparseExecutionReady(context.Context) error
	FindReparseCleanup(context.Context, *types.Knowledge, string) (*types.KnowledgeReparseCleanup, error)
	FinalizeReparseCleanup(
		context.Context,
		*types.KnowledgeReparseCleanup,
		*types.Knowledge,
		types.DocumentProcessPayload,
	) (*types.KnowledgeReparseCleanup, error)
	TransitionReparseDispatch(context.Context, *types.KnowledgeReparseCleanup, string, string) error
	ReceiveReparseDocument(context.Context, string, string, string, []byte) (context.Context, bool, error)
}
type reparseEntryFinisher interface {
	FinishReparseDocument(context.Context, string, error) error
}

type reparseEntryProtocolReader interface {
	LoadPersonalReparseMetadata(context.Context, string) (*repository.PersonalReparseMetadata, error)
}

type reparseEntryRepository struct {
	interfaces.KnowledgeRepository
	reparseEntryCleanupStore
	reparseEntryExecutionStore
	reparseEntryFinisher
	protocol        reparseEntryProtocolReader
	protocolCalls   int
	proofs          []string
	receiveMode     string
	receiveHits     int
	receiveAccepted int
	injections      int
	readFaults      int
	readFault       error
}

var (
	errReparseEntryLostReceipt = errors.New("synthetic_receive_commit_ack_lost")
	errReparseEntryRetryRead   = errors.New("synthetic_after_receive_read_unavailable")
)

type reparseEntryReadFaultKey struct{}

type reparseEntryReadCounter struct {
	interfaces.DocumentReader
	calls int
}

func (r *reparseEntryReadCounter) Read(context.Context, *types.ReadRequest) (*types.ReadResult, error) {
	r.calls++
	return nil, errors.New("unexpected synthetic document read")
}

func (r *reparseEntryRepository) ReceiveReparseDocument(
	ctx context.Context,
	id,
	queue,
	taskID string,
	body []byte,
) (context.Context, bool, error) {
	r.receiveHits++
	admitted, first, err := r.reparseEntryExecutionStore.ReceiveReparseDocument(ctx, id, queue, taskID, body)
	if err == nil && first {
		r.receiveAccepted++
	}
	if err == nil && first && r.injections == 0 {
		if r.receiveMode == "receive_commit_lost" {
			r.injections++
			return admitted, false, errReparseEntryLostReceipt
		}
		if r.receiveMode == "receive_retry_error" {
			r.injections++
			r.readFault = errReparseEntryRetryRead
			admitted = context.WithValue(admitted, reparseEntryReadFaultKey{}, true)
		}
	}
	return admitted, first, err
}

func (r *reparseEntryRepository) GetKnowledgeByID(
	ctx context.Context,
	tenant uint64,
	id string,
) (*types.Knowledge, error) {
	if armed, _ := ctx.Value(reparseEntryReadFaultKey{}).(bool); armed && r.readFault != nil {
		err := r.readFault
		r.readFault = nil
		r.readFaults++
		return nil, err
	}
	return r.KnowledgeRepository.GetKnowledgeByID(ctx, tenant, id)
}

func (r *reparseEntryRepository) LoadPersonalReparseMetadata(
	ctx context.Context,
	id string,
) (*repository.PersonalReparseMetadata, error) {
	r.protocolCalls++
	return r.protocol.LoadPersonalReparseMetadata(ctx, id)
}

func (r *reparseEntryRepository) PrepareReparseCleanup(
	ctx context.Context,
	k *types.Knowledge,
	attempt int,
	proof string,
) (*types.KnowledgeReparseCleanup, error) {
	r.proofs = append(r.proofs, proof)
	return r.reparseEntryCleanupStore.PrepareReparseCleanup(ctx, k, attempt, proof)
}

type reparseEntryKB struct {
	interfaces.KnowledgeBaseService
	repo interfaces.KnowledgeBaseRepository
}

func (s reparseEntryKB) GetKnowledgeBaseByID(ctx context.Context, id string) (*types.KnowledgeBase, error) {
	return s.repo.GetKnowledgeBaseByID(ctx, id)
}

type reparseEntryModels struct{ interfaces.ModelService }

func (reparseEntryModels) GetEmbeddingModel(context.Context, string) (embedding.Embedder, error) {
	return dimensionTestEmbedder{dimensions: 3}, nil
}

type reparseEntryIndex struct {
	interfaces.RetrieveEngineService
	indexed map[string]bool
	deletes []string
}

func (*reparseEntryIndex) EngineType() types.RetrieverEngineType {
	return types.PostgresRetrieverEngineType
}

func (*reparseEntryIndex) Support() []types.RetrieverType {
	return []types.RetrieverType{types.VectorRetrieverType}
}

func (i *reparseEntryIndex) DeleteByKnowledgeIDList(
	_ context.Context,
	ids []string,
	dimensions int,
	kind string,
) error {
	i.deletes = append(i.deletes, fmt.Sprintf("%v/%d/%s", ids, dimensions, kind))
	for _, id := range ids {
		delete(i.indexed, id)
	}
	return nil
}

type reparseEntryRegistry struct {
	interfaces.RetrieveEngineRegistry
	index *reparseEntryIndex
}

func (r reparseEntryRegistry) GetRetrieveEngineService(kind types.RetrieverEngineType) (
	interfaces.RetrieveEngineService, error,
) {
	if kind != types.PostgresRetrieverEngineType {
		return nil, fmt.Errorf("unexpected synthetic retrieval engine: %v", kind)
	}
	return r.index, nil
}

type reparseEntryChunkProbe struct {
	interfaces.ChunkRepository
	imageChecks int
	imageHits   int
}

func (r *reparseEntryChunkProbe) ListImageInfoByKnowledgeIDs(
	ctx context.Context,
	tenant uint64,
	ids []string,
) ([]interfaces.ChunkImageInfo, error) {
	r.imageChecks++
	rows, err := r.ChunkRepository.ListImageInfoByKnowledgeIDs(ctx, tenant, ids)
	if err == nil {
		for _, row := range rows {
			if value := strings.TrimSpace(row.ImageInfo); value != "" && value != "[]" {
				r.imageHits++
				break
			}
		}
	}
	return rows, err
}

type reparseEntryChunkService struct {
	interfaces.ChunkService
	repo interfaces.ChunkRepository
}

func (s reparseEntryChunkService) GetRepository() interfaces.ChunkRepository { return s.repo }

type reparseEntryQueue struct {
	interfaces.TaskInspector
	tasks        map[[2]string]*asynq.TaskInfo
	sends        int
	stops        int
	observations int
	ackMode      string
	requested    *asynq.TaskInfo
}

func (q *reparseEntryQueue) Enqueue(task *asynq.Task, opts ...asynq.Option) (*asynq.TaskInfo, error) {
	q.sends++
	queue, id := types.QueueDefault, fmt.Sprintf("synthetic-task-%d", q.sends)
	for _, opt := range opts {
		switch opt.Type() {
		case asynq.QueueOpt:
			queue = opt.Value().(string)
		case asynq.TaskIDOpt:
			id = opt.Value().(string)
		}
	}
	key := [2]string{queue, id}
	if q.tasks[key] != nil {
		return nil, asynq.ErrTaskIDConflict
	}
	info := &asynq.TaskInfo{ID: id, Queue: queue, Type: task.Type(), Payload: append([]byte(nil), task.
		Payload()...), State: asynq.TaskStatePending}
	requested := *info
	requested.Payload = append([]byte(nil), info.Payload...)
	q.requested = &requested
	switch q.ackMode {
	case "ack_wrong_id":
		info.ID = "synthetic-wrong-id"
	case "ack_wrong_queue":
		info.Queue = "synthetic-wrong-queue"
	case "ack_wrong_type":
		info.Type = "synthetic-wrong-type"
	case "ack_wrong_payload":
		info.Payload = append(info.Payload, ' ')
	case "ack_missing":
		return nil, nil
	}
	q.tasks[[2]string{info.Queue, info.ID}] = info
	if q.ackMode == "ack_lost_reply" {
		return nil, errors.New("synthetic enqueue reply lost after acceptance")
	}
	return info, nil
}

func (q *reparseEntryQueue) GetTaskInfo(queue, id string) (*asynq.TaskInfo, error) {
	info := q.tasks[[2]string{queue, id}]
	if info == nil {
		return nil, asynq.ErrTaskNotFound
	}
	return info, nil
}

func (q *reparseEntryQueue) HasQueuedTasksForKnowledge(_ context.Context, id string) (bool, error) {
	q.observations++
	for _, task := range q.tasks {
		var payload types.DocumentProcessPayload
		if err := json.Unmarshal(task.Payload, &payload); err != nil {
			return false, err
		}
		if payload.KnowledgeID == id {
			return true, nil
		}
	}
	return false, nil
}

func (q *reparseEntryQueue) CancelTasksForKnowledge(context.Context, string) (int, int, error) {
	q.stops++
	return 0, 0, nil
}

// The old entry is the diagnostic control. The fixed entry must reach the
// real Prepare after validating the source; a generic early denial is a failure.
func TestReparseKnowledgeEntryDurableCleanup(t *testing.T) {
	for _, mode := range []string{
		"scrub_error_twice", "claimed", "images_refused", "success_and_ack", "failed_generation",
		"receive_commit_lost", "receive_retry_error", "ack_wrong_id", "ack_wrong_queue", "ack_wrong_type",
		"ack_wrong_payload", "ack_lost_reply", "ack_missing",
	} {
		t.Run(mode, func(t *testing.T) {
			fixture := documentaccess.New(t)
			db, err := types.EnableAssetLifecycleGuards(fixture.DB)
			require.NoError(t, err)
			// Lite has no 3077 journal. This models the SQL repository contract,
			// not deployment or PG locking, and uses real migrated asset tables.
			require.NoError(t, db.AutoMigrate(&types.KnowledgeReparseCleanup{}))
			require.NoError(t, db.Exec("UPDATE users SET is_active=true WHERE id='A'").Error)
			require.NoError(t, db.
				Exec("UPDATE tenant_members SET role='contributor' WHERE user_id='A' AND tenant_id=1").Error)

			const body = "synthetic original\n"
			kb := types.KnowledgeBase{
				ID: "reparse-entry-kb", TenantID: 1, Name: "synthetic", Type: "document",
				EmbeddingModelID: "synthetic", SummaryModelID: "synthetic",
			}
			require.NoError(t, db.Create(&kb).Error)
			backend := types.StorageBackend{
				ID: "reparse-entry-backend", TenantID: 1, Name: "synthetic local",
				Provider: "local", Status: types.StorageBackendStatusActive,
			}
			require.NoError(t, db.Create(&backend).Error)
			base := t.TempDir()
			t.Setenv("LOCAL_STORAGE_BASE_DIR", base)
			doc := types.Knowledge{
				ID: "reparse-entry-doc", TenantID: 1, KnowledgeBaseID: kb.ID, Type: "file", Channel: "web",
				Title: "original", FileName: "original.md", FileType: "md", FileSize: int64(len(body)),
				FileHash: md5Hex(body), FilePath: types.BuildStorageBackendPath(backend.ID,
					"local://1/reparse-entry-doc/original.md"),
				ParseStatus: types.ParseStatusFinalizing, EnableStatus: "enabled", StorageSize: 20,
				PendingSubtasksCount: 1, EmbeddingModelID: "synthetic",
			}
			source := filepath.Join(base, "1", doc.ID, doc.FileName)
			require.NoError(t, os.MkdirAll(filepath.Dir(source), 0o700))
			require.NoError(t, os.WriteFile(source, []byte(body), 0o600))
			catalog := NewResourceCatalog(repository.NewResourceRepository(db))
			digest := sha256.Sum256([]byte(body))
			reference, err := catalog.Register(context.Background(), 1, doc.FilePath, interfaces.ResourceRegistration{
				Kind: "file", OriginalName: doc.FileName, Size: doc.FileSize,
				ContentHash: hex.EncodeToString(digest[:]),
			})
			require.NoError(t, err)
			doc.FilePath = reference
			require.NoError(t, db.Create(&doc).Error)
			require.NoError(t, catalog.Bind(context.Background(), reference, types.ResourceOwnerKnowledge, doc.ID,
				types.ResourceRelationSourceFile))
			chunk := types.Chunk{
				ID: "reparse-entry-chunk", TenantID: 1, KnowledgeBaseID: kb.ID,
				KnowledgeID: doc.ID, ChunkType: types.ChunkTypeText, Content: "synthetic earlier chunk",
				Status: 2, IndexStatus: "ready", IsEnabled: true,
			}
			if mode == "images_refused" {
				chunk.ImageInfo = `[{"url":"local://synthetic-image"}]`
			}
			require.NoError(t, db.Create(&chunk).Error)
			require.NoError(t, db.First(&chunk, "id=?", chunk.ID).Error)
			require.NoError(t, db.Create(&types.KnowledgeProcessingSpan{
				KnowledgeID: doc.ID, Attempt: 1, SpanID: "reparse-entry-root", Name: "knowledge_processing",
				Kind: types.SpanKindRoot, Status: types.SpanStatusDone,
			}).Error)
			if mode == "failed_generation" {
				for i, status := range []string{
					types.SpanStatusDone, types.SpanStatusFailed,
					types.SpanStatusCancelled,
				} {
					require.NoError(t, db.Create(&types.KnowledgeProcessingSpan{
						KnowledgeID: doc.ID, Attempt: 1, SpanID: fmt.Sprintf("reparse-entry-child-%d", i),
						ParentSpanID: "reparse-entry-root", Kind: types.SpanKindSubSpan,
						Name: fmt.Sprintf("child-%d", i), Status: status,
					}).Error)
				}
			}
			payload, err := json.Marshal(map[string]any{"op": "ingest", "knowledge_id": doc.ID, "attempt": 1})
			require.NoError(t, err)
			original := types.TaskPendingOp{
				TenantID: 1, TaskType: wikiTaskType, Scope: wikiTaskScope, ScopeID: kb.ID,
				DedupKey: doc.ID, Op: WikiOpIngest, Payload: payload, EnqueuedAt: time.Now().UTC(),
			}
			if mode == "claimed" {
				now := time.Now().UTC()
				original.ClaimedAt = &now
			}
			if mode == "failed_generation" {
				original.FailCount = 1
			}
			require.NoError(t, db.Create(&original).Error)
			require.NoError(t, db.First(&original, original.ID).Error)
			require.Equal(t, mode == "claimed", original.ClaimedAt != nil)
			if mode == "scrub_error_twice" {
				require.NoError(t, db.Exec(fmt.Sprintf(
					"CREATE TRIGGER reparse_entry_refuse BEFORE DELETE ON task_pending_ops WHEN OLD.id = %d "+
						"BEGIN SELECT RAISE(ABORT, 'synthetic_scrub_refused'); END", original.ID)).Error)
			}

			tenantRepo := repository.NewTenantRepository(db)
			owner, err := tenantRepo.GetTenantByID(context.Background(), 1)
			require.NoError(t, err)
			engines := types.RetrieverEngines{Engines: []types.RetrieverEngineParams{{
				RetrieverEngineType: types.PostgresRetrieverEngineType, RetrieverType: types.VectorRetrieverType,
			}}}
			require.NoError(t, db.Model(owner).Updates(map[string]any{
				"storage_used": 100, "retriever_engines": engines,
			}).Error)
			var member types.TenantMember
			require.NoError(t, db.
				Where("user_id=? AND tenant_id=? AND status=?", "A", 1, types.TenantMemberStatusActive).
				Take(&member).Error)
			caller := types.Caller{UserID: "A", TenantID: 1, Role: member.Role}
			baseContext := types.WithPrincipal(types.WithCaller(context.Background(), caller),
				types.Principal{Type: types.PrincipalWebUser, ID: "A"})
			baseContext = context.WithValue(baseContext, types.UserIDContextKey, "A")
			kbs := repository.NewKnowledgeBaseRepository(db)
			persistedKB, err := kbs.GetKnowledgeBaseByID(baseContext, kb.ID)
			require.NoError(t, err)
			grant, err := access.ResolveKB(baseContext, access.KBRequest{Caller: caller}, persistedKB,
				types.OrgRoleEditor, nil, nil)
			require.NoError(t, err)
			ctx := grant.Context(baseContext)
			require.NoError(t, access.RequireKBWrite(ctx, persistedKB))

			knowledgeRepo := repository.NewKnowledgeRepository(db)
			store, ok := knowledgeRepo.(reparseEntryCleanupStore)
			require.True(t, ok)
			execution, _ := knowledgeRepo.(reparseEntryExecutionStore)
			finisher, _ := knowledgeRepo.(reparseEntryFinisher)
			protocol, ok := knowledgeRepo.(reparseEntryProtocolReader)
			require.True(t, ok, "fixture must use the production protocol projection")
			metadata, err := protocol.LoadPersonalReparseMetadata(types.WithLegacyReadScope(ctx), doc.ID)
			require.NoError(t, err, "fixture must provide the real protocol tables and columns")
			require.NotNil(t, metadata)
			require.Empty(t, metadata.ID, "fixture must remain an ordinary document")
			observed := &reparseEntryRepository{
				KnowledgeRepository: knowledgeRepo, reparseEntryCleanupStore: store,
				reparseEntryExecutionStore: execution, reparseEntryFinisher: finisher, protocol: protocol,
			}
			index := &reparseEntryIndex{indexed: map[string]bool{doc.ID: true}}
			chunks := &reparseEntryChunkProbe{ChunkRepository: repository.NewChunkRepository(db)}
			queue := &reparseEntryQueue{tasks: make(map[[2]string]*asynq.TaskInfo), ackMode: mode}
			s := newReparseHarness(t, types.ParseStatusFinalizing).svc
			s.repo, s.kbService, s.tenantRepo = observed, reparseEntryKB{repo: kbs}, tenantRepo
			s.taskPendingRepo = repository.NewTaskPendingOpsRepository(db)
			s.storageResolver = NewStorageBackendServiceWithResources(repository.
				NewStorageBackendRepository(db), db, catalog)
			s.resourceCatalog = catalog
			loader := NewAssetResourceAccessLoader(db, repository.NewTenantAPIKeyRepository(db), nil, nil,
				NewDocumentReadPolicy(false, nil), nil)
			s.assets = NewAssetLifecycleService(db, loader, tenantRepo, nil, nil)
			s.spanTracker = NewSpanTracker(repository.NewKnowledgeSpanRepository(db), db)
			s.modelService, s.retrieveEngine = reparseEntryModels{}, reparseEntryRegistry{index: index}
			s.chunkRepo, s.chunkService = chunks, reparseEntryChunkService{repo: chunks}
			s.task, s.taskInspector = queue, queue

			reload := func() (*types.Knowledge, *types.Tenant, []types.TaskPendingOp, int64, int64) {
				t.Helper()
				row, e := knowledgeRepo.GetKnowledgeByID(types.WithLegacyReadScope(ctx), 1, doc.ID)
				require.NoError(t, e)
				account, e := tenantRepo.GetTenantByID(ctx, 1)
				require.NoError(t, e)
				var ops []types.TaskPendingOp
				var chunkCount, rootCount int64
				require.NoError(t, db.Where("scope_id=? AND dedup_key=?", kb.ID, doc.ID).Find(&ops).Error)
				require.NoError(t, db.Model(&types.Chunk{}).Where("id=?", chunk.ID).Count(&chunkCount).Error)
				require.NoError(t, db.Model(&types.KnowledgeProcessingSpan{}).
					Where("knowledge_id=? AND kind=?", doc.ID, types.SpanKindRoot).Count(&rootCount).Error)
				return row, account, ops, chunkCount, rootCount
			}
			before, account, ops, chunkCount, rootCount := reload()
			require.EqualValues(t, 100, account.StorageUsed)
			require.Equal(t, []types.TaskPendingOp{original}, ops)
			require.EqualValues(t, 1, chunkCount)
			require.EqualValues(t, 1, rootCount)
			require.EqualValues(t, 20, before.StorageSize)
			require.Equal(t, types.ParseStatusFinalizing, before.ParseStatus)
			require.NotEmpty(t, account.RetrieverEngines.Engines)
			requests := 1
			if mode == "scrub_error_twice" || mode == "success_and_ack" || mode == "failed_generation" ||
				strings.HasPrefix(mode, "ack_") {
				requests = 2
			}
			for n := 1; n <= requests; n++ {
				priorProofs := len(observed.proofs)
				priorObservations, priorImageChecks := queue.observations, chunks.imageChecks
				_, current, _, _, _ := reload()
				requestCtx := context.WithValue(types.WithLegacyReadScope(ctx), types.TenantInfoContextKey, current)
				got, callErr := s.ReparseKnowledge(requestCtx, doc.ID, nil)
				require.Equal(t, n, observed.protocolCalls, "entry must call the real protocol projection")
				row, used, pending, remainingChunks, roots := reload()
				t.Logf("leaf=%s request=%d prepare_calls=%d error=%v used=%d size=%d pending=%d chunks=%d"+
					" roots=%d index_deletes=%d sends=%d stops=%d",
					mode, n, len(observed.proofs)-priorProofs, callErr, used.StorageUsed, row.StorageSize,
					len(pending), remainingChunks, roots, len(index.deletes), queue.sends, queue.stops)
				disk, e := os.ReadFile(source)
				require.NoError(t, e)
				assert.Equal(t, body, string(disk))
				assert.Equal(t, before.FilePath, row.FilePath)
				assert.Equal(t, before.FileHash, row.FileHash)
				if mode == "images_refused" {
					assert.Equal(t, 1, queue.observations-priorObservations)
					assert.Equal(t, 1, chunks.imageChecks-priorImageChecks)
					assert.Equal(t, 1, chunks.imageHits, "must actually observe the image before refusal")
					assert.Len(t, observed.proofs[priorProofs:], 0,
						"image refusal must precede Prepare and original task removal")
				} else if (mode != "success_and_ack" && mode != "failed_generation" &&
					!strings.HasPrefix(mode, "receive_") && !strings.HasPrefix(mode, "ack_")) || n == 1 {
					assert.Equal(t, 1, queue.observations-priorObservations)
					if assert.Len(t, observed.proofs[priorProofs:], 1,
						"must reach real Prepare after original authorization") {
						proof, e := hex.DecodeString(observed.proofs[priorProofs])
						assert.NoError(t, e)
						assert.Len(t, proof, 32)
					}
				}
				if mode == "success_and_ack" || mode == "failed_generation" ||
					strings.HasPrefix(mode, "receive_") || strings.HasPrefix(mode, "ack_") {
					acknowledged := !strings.HasPrefix(mode, "ack_") || (mode == "ack_lost_reply" && n == 2)
					if acknowledged {
						assert.NoError(t, callErr)
						if assert.NotNil(t, got) {
							assert.Equal(t, doc.ID, got.ID)
						}
					} else {
						assert.ErrorIs(t, callErr, types.ErrReparseCleanupReview)
						assert.Nil(t, got)
					}
					assert.EqualValues(t, 80, used.StorageUsed)
					assert.Zero(t, row.StorageSize)
					assert.Zero(t, row.PendingSubtasksCount)
					assert.Equal(t, types.ParseStatusPending, row.ParseStatus)
					assert.Empty(t, pending)
					assert.Zero(t, remainingChunks)
					assert.EqualValues(t, 2, roots)
					assert.Equal(t, []string{"[reparse-entry-doc]/3/file"}, index.deletes)
					assert.False(t, index.indexed[doc.ID])
					assert.Equal(t, 1, queue.sends)
					taskCount := 1
					if mode == "ack_missing" {
						taskCount = 0
					}
					assert.Len(t, queue.tasks, taskCount)
					for _, task := range queue.tasks {
						var frozen types.DocumentProcessPayload
						require.NoError(t, json.Unmarshal(task.Payload, &frozen))
						if mode == "ack_wrong_type" {
							assert.NotEqual(t, types.TypeDocumentProcess, task.Type)
						} else {
							assert.Equal(t, types.TypeDocumentProcess, task.Type)
						}
						assert.Equal(t, doc.ID, frozen.KnowledgeID)
						assert.EqualValues(t, 2, frozen.Attempt)
					}
					var receipts int64
					require.NoError(t, db.Model(&types.KnowledgeReparseCleanup{}).
						Where("tenant_id=? AND knowledge_id=?", doc.TenantID, doc.ID).Count(&receipts).Error)
					assert.EqualValues(t, 1, receipts)
					var receipt types.KnowledgeReparseCleanup
					require.NoError(t, db.Where("tenant_id=? AND knowledge_id=?", doc.TenantID, doc.ID).
						Take(&receipt).Error)
					require.NotNil(t, queue.requested)
					assert.True(t, matchesReparseDispatch(&receipt, queue.requested),
						"actual send must carry the frozen identity and bytes")
					assert.Equal(t, "accounted", receipt.State)
					if acknowledged {
						assert.Equal(t, "queued", receipt.DispatchState)
					} else {
						assert.Equal(t, "unknown", receipt.DispatchState)
					}
					if n == 1 {
						before = row
					} else {
						assert.Equal(t, before, row)
						assert.Len(t, observed.proofs, 1)
						assert.Equal(t, 1, queue.observations)
					}
					if strings.HasPrefix(mode, "receive_") {
						require.NoError(t, callErr, "SDK fixture requires a successful entry first")
						require.Equal(t, 1, queue.sends)
						require.Len(t, queue.tasks, 1)
						require.Len(t, observed.proofs, 1)
						require.Equal(t, 1, queue.observations)
						observed.receiveMode = mode
						exerciseReparseEntryReceive(t, s, observed, queue, db, doc.ID, mode)
						after, account, ops, chunks, roots := reload()
						assert.Equal(t, before, after)
						assert.EqualValues(t, 80, account.StorageUsed)
						assert.Empty(t, ops)
						assert.Zero(t, chunks)
						assert.EqualValues(t, 2, roots)
						assert.Len(t, index.deletes, 1)
						assert.Equal(t, 1, queue.sends)
					}
					continue
				}
				if mode == "scrub_error_twice" {
					assert.ErrorContains(t, callErr, "synthetic_scrub_refused")
				} else {
					assert.ErrorIs(t, callErr, types.ErrReparseCleanupReview)
				}
				assert.EqualValues(t, 100, used.StorageUsed)
				assert.Equal(t, before, row)
				assert.Equal(t, []types.TaskPendingOp{original}, pending)
				if assert.EqualValues(t, 1, remainingChunks) {
					var retainedChunk types.Chunk
					require.NoError(t, db.First(&retainedChunk, "id=?", chunk.ID).Error)
					assert.Equal(t, chunk, retainedChunk)
				}
				assert.EqualValues(t, 1, roots)
				assert.True(t, index.indexed[doc.ID])
				assert.Empty(t, index.deletes)
				assert.Zero(t, queue.sends)
				assert.Zero(t, queue.stops)
			}
		})
	}
}

func TestReparseNonFileRetainsExistingProtocol(t *testing.T) {
	h := newReparseHarness(t, types.ParseStatusCompleted)
	h.repo.row.Type = "url"
	h.repo.row.FilePath = ""
	h.repo.row.Source = "https://example.invalid/synthetic-document"
	reader := &reparseEntryReadCounter{}
	h.svc.documentReader = reader // URL admission resolves a reader without parsing.
	got, err := h.svc.ReparseKnowledge(h.ctx, h.repo.row.ID, nil)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Len(t, h.tasks.payloads, 1)
	require.Equal(t, h.repo.row.ID, h.tasks.payloads[0].KnowledgeID)
	require.Equal(t, h.repo.row.Source, h.tasks.payloads[0].URL)
	require.Zero(t, reader.calls)
}

// Use an actual SDK server to supply task ID/queue context. No synthetic
// context key or helper-only replacement of ProcessDocument is involved.
func exerciseReparseEntryReceive(
	t *testing.T,
	s *knowledgeService,
	repo *reparseEntryRepository,
	q *reparseEntryQueue,
	db *gorm.DB,
	kid,
	mode string,
) {
	t.Helper()
	reader := &reparseEntryReadCounter{}
	s.documentReader = reader
	require.Len(t, q.tasks, 1)
	var info *asynq.TaskInfo
	for _, task := range q.tasks {
		info = task
	}
	redis := miniredis.RunT(t)
	opt := asynq.RedisClientOpt{Addr: redis.Addr()}
	client := asynq.NewClient(opt)
	t.Cleanup(func() { _ = client.Close() })
	worker := asynq.NewServer(opt, asynq.Config{
		Concurrency: 1, Queues: map[string]int{info.Queue: 1},
		TaskCheckInterval: 10 * time.Millisecond, ShutdownTimeout: time.Second, LogLevel: asynq.FatalLevel,
	})
	type receipt struct{ DispatchState, ExecutionState, ExecutionOwner string }
	type result struct {
		first, second, stateErr error
		id, queue               string
		afterFirst              receipt
	}
	done := make(chan result, 1)
	require.NoError(t, worker.Start(asynq.HandlerFunc(func(ctx context.Context, task *asynq.Task) error {
		id, _ := asynq.GetTaskID(ctx)
		queue, _ := asynq.GetQueueName(ctx)
		first := s.ProcessDocument(ctx, task)
		var firstState receipt
		stateErr := db.Table("knowledge_reparse_cleanups").
			Where("knowledge_id=? AND task_id=? AND task_queue=?", kid, id, queue).Take(&firstState).Error
		second := s.ProcessDocument(ctx, task)
		done <- result{first: first, second: second, stateErr: stateErr, id: id, queue: queue, afterFirst: firstState}
		return nil
	})))
	t.Cleanup(worker.Shutdown)
	_, err := client.Enqueue(asynq.NewTask(info.Type, info.Payload), asynq.TaskID(info.ID), asynq.Queue(info.Queue),
		asynq.MaxRetry(0))
	require.NoError(t, err)
	var got result
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("real SDK receive window did not finish")
	}
	// Record target reach BEFORE the first classification assertion.
	t.Logf("receive=%s sdk_id_match=%t sdk_queue_match=%t calls=%d read_faults=%d"+
		" document_reads=%d first=%v second=%v sends=%d", mode, got.id == info.ID, got.queue == info.Queue,
		repo.receiveHits, repo.readFaults, reader.calls, got.first, got.second, q.sends)
	require.Equal(t, info.ID, got.id)
	require.Equal(t, info.Queue, got.queue)
	require.Equal(t, 2, repo.receiveHits)
	require.Equal(t, 1, repo.receiveAccepted)
	require.Equal(t, 1, repo.injections)
	require.Zero(t, reader.calls)
	if mode == "receive_commit_lost" {
		require.ErrorIs(t, got.first, errReparseEntryLostReceipt)
		require.Zero(t, repo.readFaults)
	} else {
		require.ErrorIs(t, got.first, errReparseEntryRetryRead)
		require.Equal(t, 1, repo.readFaults)
	}
	require.ErrorIs(t, got.second, types.ErrReparseCleanupReview,
		"a transport receipt is not proof that parent processing completed")
	var state receipt
	require.NoError(t, got.stateErr)
	require.NoError(t, db.Table("knowledge_reparse_cleanups").
		Where("knowledge_id=? AND task_id=? AND task_queue=?", kid, info.ID, info.Queue).Take(&state).Error)
	require.Equal(t, got.afterFirst, state, "the duplicate must not change the first receipt")
	require.Equal(t, "received", state.DispatchState)
	if mode == "receive_commit_lost" {
		require.Equal(t, "claimed", state.ExecutionState)
	} else {
		require.Equal(t, "review", state.ExecutionState)
	}
	require.NotEmpty(t, state.ExecutionOwner)
}
