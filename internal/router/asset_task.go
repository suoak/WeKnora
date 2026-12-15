// Package router wires HTTP endpoints and asynchronous task handlers.
package router

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/hibiken/asynq"
)

func withAssetTaskFence(
	svc interfaces.KnowledgeService, next func(context.Context, *asynq.Task) error,
) func(context.Context, *asynq.Task) error {
	return func(ctx context.Context, task *asynq.Task) error {
		if task.Type() == types.TypeKnowledgeListDelete || task.Type() == types.TypeKBDelete {
			if isolator, ok := svc.(interface {
				IsolateAssetDestructiveTask(context.Context, *asynq.Task) (bool, error)
			}); ok {
				if handled, err := isolator.IsolateAssetDestructiveTask(ctx, task); handled {
					return err
				}
			}
		}
		switch task.Type() {
		case types.TypeDocumentProcess, types.TypeFeishuApplicationProcess, types.TypeManualProcess,
			types.TypeChunkExtract, types.TypeQuestionGeneration, types.TypeSummaryGeneration,
			types.TypeDataTableSummary, types.TypeImageMultimodal, types.TypeKnowledgePostProcess,
			types.TypeKnowledgeAutoTag, types.TypeKnowledgeListDelete, types.TypeKBDelete,
			types.TypeKnowledgeListReparse, types.TypeKnowledgeMove, types.TypeWikiIngest,
			types.TypeWikiPageRefresh, types.TypeWikiFinalize, types.TypeDataSourceSync, types.TypeFAQImport,
			types.TypeKnowledgeBaseProfile:
		default:
			return next(ctx, task)
		}
		if svc == nil {
			return next(ctx, task)
		}
		guard, ok := svc.GetRepository().(interface {
			AssetTaskContext(context.Context, uint64, string, string, int64) (context.Context, bool, error)
		})
		if !ok {
			return next(ctx, task)
		}
		var payload struct {
			TenantID         uint64   `json:"tenant_id"`
			KnowledgeID      string   `json:"knowledge_id"`
			ChunkID          string   `json:"chunk_id"`
			LifecycleVersion int64    `json:"lifecycle_version"`
			KnowledgeIDs     []string `json:"knowledge_ids"`
			KnowledgeBaseID  string   `json:"knowledge_base_id"`
		}
		if err := json.Unmarshal(task.Payload(), &payload); err != nil {
			return next(ctx, task)
		}
		if task.Type() == types.TypeKnowledgeListDelete || task.Type() == types.TypeKBDelete {
			if destructive, ok := svc.GetRepository().(interface {
				CheckAssetDestructiveTask(context.Context, uint64, string, []string) error
			}); ok {
				err := destructive.CheckAssetDestructiveTask(ctx, payload.TenantID,
					payload.KnowledgeBaseID, payload.KnowledgeIDs)
				if errors.Is(err, types.ErrAssetTaskSuperseded) {
					return nil
				}
				if err != nil {
					return err
				}
			}
		}
		guarded, _, err := guard.AssetTaskContext(ctx, payload.TenantID,
			payload.KnowledgeID, payload.ChunkID, payload.LifecycleVersion)
		if errors.Is(err, types.ErrAssetNotVisible) || errors.Is(err, types.ErrAssetTaskSuperseded) {
			return nil
		}
		if err != nil {
			return err
		}
		err = next(guarded, task)
		if errors.Is(err, types.ErrAssetNotVisible) || errors.Is(err, types.ErrAssetTaskSuperseded) {
			return nil
		}
		return err
	}
}
