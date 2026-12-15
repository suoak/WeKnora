package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/application/service/retriever"
	werrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/tracing/langfuse"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"gorm.io/gorm"
)

// knowledgeTagService implements KnowledgeTagService.
type knowledgeTagService struct {
	kbService      interfaces.KnowledgeBaseService
	repo           interfaces.KnowledgeTagRepository
	knowledgeRepo  interfaces.KnowledgeRepository
	chunkRepo      interfaces.ChunkRepository
	retrieveEngine interfaces.RetrieveEngineRegistry
	ownership      retriever.TenantStoreOwnership
	modelService   interfaces.ModelService
	task           interfaces.TaskEnqueuer
	kbShareService interfaces.KBShareService
	tenantRepo     interfaces.TenantRepository
	audit          interfaces.AuditLogService
}

// NewKnowledgeTagService creates a new tag service.
func NewKnowledgeTagService(
	kbService interfaces.KnowledgeBaseService,
	repo interfaces.KnowledgeTagRepository,
	knowledgeRepo interfaces.KnowledgeRepository,
	chunkRepo interfaces.ChunkRepository,
	retrieveEngine interfaces.RetrieveEngineRegistry,
	ownership retriever.TenantStoreOwnership,
	modelService interfaces.ModelService,
	task interfaces.TaskEnqueuer,
	kbShareService interfaces.KBShareService,
	tenantRepo interfaces.TenantRepository,
	audit interfaces.AuditLogService,
) (interfaces.KnowledgeTagService, error) {
	return &knowledgeTagService{
		kbService:      kbService,
		repo:           repo,
		knowledgeRepo:  knowledgeRepo,
		chunkRepo:      chunkRepo,
		retrieveEngine: retrieveEngine,
		ownership:      ownership,
		modelService:   modelService,
		task:           task,
		kbShareService: kbShareService,
		tenantRepo:     tenantRepo,
		audit:          audit,
	}, nil
}

// ListTags lists all tags for a knowledge base with usage stats.
func (s *knowledgeTagService) ListTags(
	ctx context.Context,
	kbID string,
	page *types.Pagination,
	keyword string,
) (*types.PageResult, error) {
	if kbID == "" {
		return nil, werrors.NewBadRequestError("知识库ID不能为空")
	}
	if page == nil {
		page = &types.Pagination{}
	}
	keyword = strings.TrimSpace(keyword)
	// Ensure KB exists
	kb, err := s.kbService.GetKnowledgeBaseByID(ctx, kbID)
	if err != nil {
		return nil, err
	}

	effectiveTenantID, err := resolveKBReadTenant(ctx, kb, s.kbShareService)
	if err != nil {
		return nil, err
	}

	tags, total, err := s.repo.ListByKB(ctx, effectiveTenantID, kbID, page, keyword)
	if err != nil {
		return nil, err
	}

	if len(tags) == 0 {
		return types.NewPageResult(total, page, []*types.KnowledgeTagWithStats{}), nil
	}

	// Collect all tag IDs for batch query
	tagIDs := make([]string, 0, len(tags))
	for _, tag := range tags {
		if tag != nil {
			tagIDs = append(tagIDs, tag.ID)
		}
	}

	// Batch query all reference counts in 2 SQL queries instead of 2*N
	countsMap, err := s.repo.BatchCountReferences(ctx, effectiveTenantID, kbID, tagIDs)
	if err != nil {
		logger.ErrorWithFields(ctx, err, map[string]interface{}{
			"kb_id": kbID,
		})
		return nil, err
	}

	results := make([]*types.KnowledgeTagWithStats, 0, len(tags))
	for _, tag := range tags {
		if tag == nil {
			continue
		}
		counts := countsMap[tag.ID]
		results = append(results, &types.KnowledgeTagWithStats{
			KnowledgeTag:   *tag,
			KnowledgeCount: counts.KnowledgeCount,
			ChunkCount:     counts.ChunkCount,
		})
	}

	return types.NewPageResult(total, page, results), nil
}

// CreateTag creates a new tag under a KB.
func (s *knowledgeTagService) CreateTag(
	ctx context.Context,
	kbID string,
	name string,
	color string,
	sortOrder int,
) (*types.KnowledgeTag, error) {
	name = strings.TrimSpace(name)
	if kbID == "" || name == "" {
		return nil, werrors.NewBadRequestError("知识库ID和标签名称不能为空")
	}
	if utf8.RuneCountInString(name) > 128 || strings.ContainsFunc(name, unicode.IsControl) {
		return nil, werrors.NewBadRequestError("标签名称不能超过128个字符或包含控制字符")
	}
	kb, err := s.kbService.GetKnowledgeBaseByID(ctx, kbID)
	if err != nil {
		return nil, err
	}
	ctx, err = requireKBWrite(ctx, kb)
	if err != nil {
		return nil, err
	}

	// Check if tag with same name already exists
	existingTag, err := s.repo.GetByName(ctx, kb.TenantID, kbID, name)
	if err == nil && existingTag != nil {
		return nil, werrors.NewConflictError("标签名称已存在")
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}

	now := time.Now()
	// "未分类" tag should have the lowest sort order to appear first
	if name == types.UntaggedTagName {
		sortOrder = -1
	}
	tag := &types.KnowledgeTag{
		ID:              uuid.New().String(),
		TenantID:        kb.TenantID,
		KnowledgeBaseID: kb.ID,
		Name:            name,
		Color:           strings.TrimSpace(color),
		SortOrder:       sortOrder,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := s.repo.Create(ctx, tag); err != nil {
		// The existing unique index is authoritative when concurrent callers
		// both pass the preflight lookup. Keep the API's 409 contract so the
		// picker can query and reuse the winning tag, without hiding DB errors.
		if existing, lookupErr := s.repo.GetByName(ctx, kb.TenantID, kbID, name); lookupErr == nil && existing != nil {
			return nil, werrors.NewConflictError("标签名称已存在")
		}
		return nil, err
	}
	recordKBActivity(ctx, s.audit, tag.TenantID, tag.KnowledgeBaseID, types.AuditActionTagCreated,
		"knowledge_tag", tag.ID, types.AuditOutcomeSuccess, map[string]any{"name": tag.Name})
	return tag, nil
}

// UpdateTag updates tag basic information.
func (s *knowledgeTagService) UpdateTag(
	ctx context.Context,
	id string,
	name *string,
	color *string,
	sortOrder *int,
) (*types.KnowledgeTag, error) {
	if id == "" {
		return nil, werrors.NewBadRequestError("标签ID不能为空")
	}
	tenantID, ok := types.TenantIDFromContext(ctx)
	if !ok || tenantID == 0 {
		return nil, werrors.NewForbiddenError("无权修改标签")
	}
	tag, err := s.repo.GetByID(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	_, ctx, err = s.requireTagWrite(ctx, tag)
	if err != nil {
		return nil, err
	}

	if name != nil {
		newName := strings.TrimSpace(*name)
		if newName == "" {
			return nil, werrors.NewBadRequestError("标签名称不能为空")
		}
		tag.Name = newName
	}
	if color != nil {
		tag.Color = strings.TrimSpace(*color)
	}
	if sortOrder != nil {
		tag.SortOrder = *sortOrder
	}
	tag.UpdatedAt = time.Now()
	if err := s.repo.Update(ctx, tag); err != nil {
		return nil, err
	}
	recordKBActivity(ctx, s.audit, tag.TenantID, tag.KnowledgeBaseID, types.AuditActionTagUpdated,
		"knowledge_tag", tag.ID, types.AuditOutcomeSuccess, map[string]any{"name": tag.Name})
	return tag, nil
}

// DeleteTag deletes a tag. When force=true, also deletes all chunks under this tag.
// For document-type knowledge bases, also deletes all knowledge files under this tag.
// When contentOnly=true, only deletes the content under the tag but keeps the tag itself.
func (s *knowledgeTagService) DeleteTag(ctx context.Context, id string, force bool, contentOnly bool, excludeIDs []string) error {
	if id == "" {
		return werrors.NewBadRequestError("标签ID不能为空")
	}
	tenantID, ok := types.TenantIDFromContext(ctx)
	if !ok || tenantID == 0 {
		return werrors.NewForbiddenError("无权修改标签")
	}
	tag, err := s.repo.GetByID(ctx, tenantID, id)
	if err != nil {
		return err
	}
	kb, ctx, err := s.requireTagWrite(ctx, tag)
	if err != nil {
		return err
	}
	if err := s.validateTagDeleteExclusions(ctx, kb, excludeIDs); err != nil {
		return err
	}
	ctx, err = withKBWriteTenantInfo(ctx, kb, s.tenantRepo)
	if err != nil {
		return err
	}

	kCount, cCount, err := s.repo.CountReferences(ctx, tenantID, tag.KnowledgeBaseID, tag.ID)
	if err != nil {
		return err
	}

	// Get tenant info for effective engines
	tenantInfo, _ := types.TenantInfoFromContext(ctx)

	// Helper function to delete chunks and enqueue index deletion task
	deleteChunksAndEnqueueIndexDelete := func() error {
		work := ctx
		proof := types.AssetTaskContext{}
		if snapshot, ok := s.chunkRepo.(interface {
			SnapshotAssetTagDelete(
				context.Context, uint64, string, string, []string,
			) (types.AssetTaskContext, []string, error)
		}); ok {
			captured, ids, err := snapshot.SnapshotAssetTagDelete(ctx, tenantID, kb.ID, tag.ID, excludeIDs)
			if err != nil {
				return err
			}
			proof = captured
			if adapter, ok := s.knowledgeRepo.(interface {
				AssetBatchTaskContext(
					context.Context, uint64, string, []string, []string, types.AssetTaskContext,
				) (context.Context, []string, []string, error)
			}); ok {
				guarded, _, _, err := adapter.AssetBatchTaskContext(ctx, tenantID, kb.ID, nil, ids, proof)
				if err != nil {
					return err
				}
				work = guarded
			}
		}
		// Delete chunks and get their IDs
		var deletedIDs []string
		var err error
		if atomic, ok := s.chunkRepo.(interface {
			DeleteChunksByTagIDWithAssetTask(
				context.Context, uint64, string, string, []string, types.IndexDeletePayload,
			) ([]string, error)
		}); ok && len(proof.Resources) != 0 {
			proof.DispatchKey = "asset-index-delete:" + uuid.NewString()
			intent := types.IndexDeletePayload{
				AssetTaskContext: proof, TenantID: tenantID, KnowledgeBaseID: kb.ID,
				EmbeddingModelID: kb.EmbeddingModelID, KBType: string(kb.Type),
				EffectiveEngines: tenantInfo.GetEffectiveEngines(), VectorStoreID: kb.VectorStoreID,
			}
			langfuse.InjectTracing(work, &intent)
			deletedIDs, err = atomic.DeleteChunksByTagIDWithAssetTask(work, tenantID, kb.ID, tag.ID, excludeIDs, intent)
		} else {
			deletedIDs, err = s.chunkRepo.DeleteChunksByTagID(work, tenantID, tag.KnowledgeBaseID, tag.ID, excludeIDs)
		}
		if err != nil {
			logger.Errorf(ctx, "Failed to delete chunks by tag ID %s: %v", tag.ID, err)
			return werrors.NewInternalServerError("删除标签下的数据失败")
		}

		// Enqueue async index deletion task for the deleted chunks
		if len(deletedIDs) > 0 {
			s.enqueueIndexDeleteTask(work, tenantID, kb.ID, kb.EmbeddingModelID, string(kb.Type), deletedIDs,
				tenantInfo.GetEffectiveEngines(), kb.VectorStoreID, proof)
		}

		logger.Infof(ctx, "Deleted %d chunks under tag %s", len(deletedIDs), tag.ID)
		return nil
	}

	// Helper function to enqueue knowledge list delete task for document-type knowledge bases
	enqueueKnowledgeDeleteTask := func() error {
		if kb.Type != types.KnowledgeBaseTypeDocument {
			return nil
		}
		// Get all knowledge IDs under this tag
		knowledgeIDs, err := s.knowledgeRepo.ListIDsByTagIDs(ctx, tenantID, kb.ID, []string{tag.ID})
		if err != nil {
			logger.Errorf(ctx, "Failed to list knowledge IDs by tag ID %s: %v", tag.ID, err)
			return werrors.NewInternalServerError("获取标签下的文档失败")
		}
		if len(knowledgeIDs) == 0 {
			return nil
		}
		// Enqueue async task to delete knowledge files
		payload := types.KnowledgeListDeletePayload{
			KnowledgeBaseID: kb.ID,
			TenantID:        tenantID,
			KnowledgeIDs:    knowledgeIDs,
			Initiator:       types.TaskInitiatorFromContext(ctx),
		}
		types.StampAssetTask(ctx, &payload)
		langfuse.InjectTracing(ctx, &payload)
		payloadBytes, err := json.Marshal(payload)
		if err != nil {
			logger.Errorf(ctx, "Failed to marshal knowledge list delete payload: %v", err)
			return werrors.NewInternalServerError("删除标签下的文档失败")
		}
		task := asynq.NewTask(types.TypeKnowledgeListDelete, payloadBytes,
			asynq.Queue(types.QueueMaintenance), asynq.MaxRetry(3), asynq.Timeout(2*time.Hour))
		info, err := s.task.Enqueue(task)
		if err != nil {
			logger.Errorf(ctx, "Failed to enqueue knowledge list delete task: %v", err)
			return werrors.NewInternalServerError("删除标签下的文档失败")
		}
		logger.Infof(ctx, "Enqueued knowledge list delete task %s for %d knowledge files under tag %s", info.ID, len(knowledgeIDs), tag.ID)
		return nil
	}

	// contentOnly mode: only delete content, keep the tag
	if contentOnly {
		// For document-type KB, delete knowledge files first (which will also delete chunks)
		if kb.Type == types.KnowledgeBaseTypeDocument && kCount > 0 {
			if err := enqueueKnowledgeDeleteTask(); err != nil {
				return err
			}
		} else if cCount > 0 {
			// For FAQ-type KB, only delete chunks
			if err := deleteChunksAndEnqueueIndexDelete(); err != nil {
				return err
			}
		}
		recordKBActivity(ctx, s.audit, tenantID, tag.KnowledgeBaseID, types.AuditActionTagUpdated,
			"knowledge_tag", tag.ID, types.AuditOutcomeSuccess,
			map[string]any{"name": tag.Name, "content_cleared": true, "excluded_count": len(excludeIDs)})
		return nil
	}

	if !force && (kCount > 0 || cCount > 0) {
		return werrors.NewBadRequestError("标签仍有知识或FAQ条目引用，无法删除")
	}

	// When force=true, delete all content under this tag first
	if force {
		// For document-type KB, delete knowledge files first (which will also delete chunks)
		if kb.Type == types.KnowledgeBaseTypeDocument && kCount > 0 {
			if err := enqueueKnowledgeDeleteTask(); err != nil {
				return err
			}
		} else if cCount > 0 {
			// For FAQ-type KB, only delete chunks
			if err := deleteChunksAndEnqueueIndexDelete(); err != nil {
				return err
			}
		}
	}

	// If there are excludeIDs, we cannot delete the tag itself as it still has content
	if len(excludeIDs) > 0 {
		recordKBActivity(ctx, s.audit, tenantID, tag.KnowledgeBaseID, types.AuditActionTagUpdated,
			"knowledge_tag", tag.ID, types.AuditOutcomeSuccess,
			map[string]any{"name": tag.Name, "content_cleared": true, "excluded_count": len(excludeIDs)})
		return nil
	}
	if err := s.repo.Delete(ctx, tenantID, id); err != nil {
		return err
	}
	recordKBActivity(ctx, s.audit, tenantID, tag.KnowledgeBaseID, types.AuditActionTagDeleted,
		"knowledge_tag", tag.ID, types.AuditOutcomeSuccess,
		map[string]any{"name": tag.Name, "force": force})
	return nil
}

// enqueueIndexDeleteTask enqueues an async task for index deletion (low priority).
//
// vectorStoreID is captured from the owning KB at enqueue time and snapshotted
// into the payload so the worker can route to the correct store even if the
// KB is deleted or rebound before the task runs.
func (s *knowledgeTagService) enqueueIndexDeleteTask(ctx context.Context,
	tenantID uint64, kbID, embeddingModelID, kbType string, chunkIDs []string,
	effectiveEngines []types.RetrieverEngineParams, vectorStoreID *string,
	proof ...types.AssetTaskContext,
) {
	payload := types.IndexDeletePayload{
		TenantID:         tenantID,
		KnowledgeBaseID:  kbID,
		EmbeddingModelID: embeddingModelID,
		KBType:           kbType,
		ChunkIDs:         chunkIDs,
		EffectiveEngines: effectiveEngines,
		VectorStoreID:    vectorStoreID,
	}
	if len(proof) != 0 {
		payload.AssetTaskContext = proof[0]
	}
	types.StampAssetTask(ctx, &payload)
	langfuse.InjectTracing(ctx, &payload)
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		logger.Errorf(ctx, "Failed to marshal index delete payload: %v", err)
		return
	}

	options := []asynq.Option{asynq.Queue(types.QueueMaintenance), asynq.MaxRetry(10), asynq.Timeout(time.Hour)}
	if payload.DispatchKey != "" {
		options = append(options, asynq.TaskID(payload.DispatchKey))
	}
	task := asynq.NewTask(types.TypeIndexDelete, payloadBytes, options...)
	info, err := s.task.Enqueue(task)
	if err != nil {
		logger.Errorf(ctx, "Failed to enqueue index delete task: %v", err)
		return
	}
	logger.Infof(ctx, "Enqueued index delete task: %s for %d chunks", info.ID, len(chunkIDs))
}

// ProcessIndexDelete handles async index deletion task
func (s *knowledgeTagService) ProcessIndexDelete(ctx context.Context, t *asynq.Task) (result error) {
	var payload types.IndexDeletePayload
	if err := json.Unmarshal(t.Payload(), &payload); err != nil {
		logger.Errorf(ctx, "Failed to unmarshal index delete payload: %v", err)
		return err
	}
	defer func() {
		if payload.DispatchKey == "" {
			return
		}
		if errors.Is(result, asynq.SkipRetry) {
			if outbox, ok := s.knowledgeRepo.(interface {
				TerminalAssetIndexDispatch(context.Context, uint64, string) error
			}); ok {
				if err := outbox.TerminalAssetIndexDispatch(ctx, payload.TenantID, payload.DispatchKey); err != nil {
					// Keep dependency/cancellation failures retryable until the
					// permanent denial is durable; SkipRetry would strand it.
					result = fmt.Errorf("record permanent index cleanup denial: %w", err)
				}
			}
			return
		}
		if result != nil {
			return
		}
		if outbox, ok := s.knowledgeRepo.(interface {
			CompleteAssetIndexDispatch(context.Context, uint64, string) error
		}); ok {
			result = outbox.CompleteAssetIndexDispatch(ctx, payload.TenantID, payload.DispatchKey)
		}
	}()

	// Set tenant context for downstream services
	ctx = context.WithValue(ctx, types.TenantIDContextKey, payload.TenantID)
	if adapter, ok := s.knowledgeRepo.(interface {
		AssetBatchTaskContext(
			context.Context, uint64, string, []string, []string, types.AssetTaskContext,
		) (context.Context, []string, []string, error)
	}); ok {
		guarded, _, chunks, err := adapter.AssetBatchTaskContext(ctx, payload.TenantID, payload.KnowledgeBaseID,
			nil, payload.ChunkIDs, payload.AssetTaskContext)
		if errors.Is(err, types.ErrAssetTaskSuperseded) || errors.Is(err, types.ErrAssetNotVisible) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(chunks) == 0 {
			return nil
		}
		ctx, payload.ChunkIDs = guarded, chunks
	} else {
		// No adapter can prove this legacy chunk-only delivery's owner.
		return nil
	}

	logger.Infof(ctx, "Processing index delete task for %d chunks in KB %s", len(payload.ChunkIDs), payload.KnowledgeBaseID)

	// Create retrieve engine.
	// The factory verifies the payload's tenant owns the bound store, so a
	// tampered queue entry cannot reach a cross-tenant store.
	// Forbidden/NotFound are non-retryable — SkipRetry prevents burning the
	// full retry budget on an unrecoverable task.
	retrieveEngine, err := retriever.CreateRetrieveEngineFromPayload(
		ctx, s.retrieveEngine, s.ownership,
		payload.TenantID, payload.EffectiveEngines, payload.VectorStoreID,
	)
	if errors.Is(err, retriever.ErrVectorStoreForbidden) ||
		errors.Is(err, retriever.ErrVectorStoreNotFound) {
		logger.Errorf(ctx, "Index delete task aborted: %v (tenant=%d, kb=%s)", err, payload.TenantID, payload.KnowledgeBaseID)
		return asynq.SkipRetry
	}
	// ErrVectorStoreUnavailable deliberately falls through to the retry path
	// below: the store exists and its engine may build on a later attempt.
	if err != nil {
		logger.Warnf(ctx, "Failed to create retrieve engine for index cleanup: %v", err)
		return err
	}

	// Get embedding model dimensions
	embeddingModel, err := s.modelService.GetEmbeddingModel(ctx, payload.EmbeddingModelID)
	if err != nil {
		logger.Warnf(ctx, "Failed to get embedding model for index cleanup: %v", err)
		return err
	}

	// Delete indices in batches to avoid overwhelming the backend
	const batchSize = 100
	chunkIDs := payload.ChunkIDs
	dimension := embeddingModel.GetDimensions()

	for i := 0; i < len(chunkIDs); i += batchSize {
		end := i + batchSize
		if end > len(chunkIDs) {
			end = len(chunkIDs)
		}
		batch := chunkIDs[i:end]

		if err := retrieveEngine.DeleteByChunkIDList(ctx, batch, dimension, payload.KBType); err != nil {
			logger.Warnf(ctx, "Failed to delete indices for chunks batch [%d-%d]: %v", i, end, err)
			return err
		}
		logger.Debugf(ctx, "Deleted indices batch [%d-%d] of %d chunks", i, end, len(chunkIDs))
	}

	logger.Infof(ctx, "Successfully deleted indices for %d chunks", len(payload.ChunkIDs))
	return nil
}

// FindOrCreateTagByName finds a tag by name or creates it if not exists.
func (s *knowledgeTagService) FindOrCreateTagByName(ctx context.Context, kbID string, name string) (*types.KnowledgeTag, error) {
	name = strings.TrimSpace(name)
	if kbID == "" || name == "" {
		return nil, werrors.NewBadRequestError("知识库ID和标签名称不能为空")
	}

	kb, err := s.kbService.GetKnowledgeBaseByID(ctx, kbID)
	if err != nil {
		return nil, err
	}
	ctx, err = requireKBWrite(ctx, kb)
	if err != nil {
		return nil, err
	}

	tenantID := kb.TenantID

	// 先尝试查找现有标签
	tag, err := s.repo.GetByName(ctx, tenantID, kbID, name)
	if err == nil {
		return tag, nil
	}

	// 如果不是 not found 错误，直接返回
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}

	// 创建新标签
	return s.CreateTag(ctx, kbID, name, "", 0)
}
