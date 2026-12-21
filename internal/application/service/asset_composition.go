package service

import (
	"context"
	"fmt"
	"net/http"

	"github.com/Tencent/WeKnora/internal/application/access"
	apperrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/hibiken/asynq"
	"gorm.io/gorm/clause"
)

// ConfigureKnowledgeAssetLifecycle routes ordinary knowledge deletion through retention.
func ConfigureKnowledgeAssetLifecycle(s interfaces.KnowledgeService,
	assets *AssetLifecycleService,
) (interfaces.KnowledgeService, error) {
	concrete, ok := s.(*knowledgeService)
	if !ok {
		return nil, access.ErrForbidden
	}
	concrete.assets = assets
	return s, nil
}

// ConfigureKnowledgeBaseAssetGovernance protects destructive whole-library operations.
func ConfigureKnowledgeBaseAssetGovernance(s interfaces.KnowledgeBaseService,
	assets *AssetLifecycleService,
) (interfaces.KnowledgeBaseService, error) {
	concrete, ok := s.(*knowledgeBaseService)
	if !ok || assets == nil {
		return nil, access.ErrForbidden
	}
	concrete.assetsGoverned = true
	concrete.assets = assets
	return s, nil
}

// ConfigureTenantAssetGovernance protects destructive workspace operations.
func ConfigureTenantAssetGovernance(s interfaces.TenantService,
	assets *AssetLifecycleService,
) (interfaces.TenantService, error) {
	concrete, ok := s.(*tenantService)
	if !ok || assets == nil {
		return nil, access.ErrForbidden
	}
	concrete.assetsGoverned = true
	return s, nil
}

func assetDestructiveOperationUnavailable() error {
	return &apperrors.AppError{
		Code: apperrors.ErrConflict, HTTPCode: http.StatusConflict,
		Message: "该操作涉及组织或受保护知识资产，系统未执行删除；可将普通文档移入回收站，个人空间中的个人知识库可移入回收站",
		Details: map[string]any{"reason": "protected_container"},
	}
}

func (s *knowledgeService) assetAwareDelete(ctx context.Context, ids []string) (bool, error) {
	if s.assets == nil {
		return false, nil
	}
	if _, internal := ctx.Value(knowledgeCleanupKey{}).(knowledgeCleanupScope); internal {
		// A persisted chat/reference relationship is not an authority to destroy
		// a formal organization document. Keep the asset when its reference goes.
		// TemporaryDocument resources retain their separate existing cleanup path.
		return true, nil
	}
	_, err := s.assets.Trash(ctx, AssetTrashRequest{IDs: ids})
	return true, err
}

// IsolateAssetDestructiveTask runs before task visibility fences so old
// deliveries retain durable evidence instead of being silently acknowledged.
func (s *knowledgeService) IsolateAssetDestructiveTask(ctx context.Context, task *asynq.Task) (bool, error) {
	if s.assets == nil {
		return false, nil
	}
	return true, s.assets.IsolateLegacyDelete(ctx, task)
}

// IsolateLegacyDelete retains the complete old task as evidence. New workers
// never execute the destructive pre-upgrade payload against managed assets.
func (s *AssetLifecycleService) IsolateLegacyDelete(ctx context.Context, task *asynq.Task) error {
	taskID, _ := asynq.GetTaskID(ctx)
	if taskID == "" {
		taskID = assetFactDigest(task.Payload())
	}
	op := types.TaskPendingOp{
		TaskType: "asset:legacy-delete", Scope: "asset_legacy_delete",
		ScopeID: taskID, Op: "isolated", DedupKey: taskID, Payload: task.Payload(),
	}
	var count int64
	err := s.db.WithContext(ctx).Model(&types.TaskPendingOp{}).
		Where("task_type=? AND scope_id=?", op.TaskType, taskID).Count(&count).Error
	if err != nil {
		return err
	}
	if count == 0 {
		if err := s.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&op).Error; err != nil {
			return err
		}
	}
	return fmt.Errorf("legacy destructive delete isolated with durable evidence: %w", asynq.SkipRetry)
}
