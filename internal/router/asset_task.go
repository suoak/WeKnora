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
			types.TypeKnowledgeBaseProfile, types.TypeIndexDelete:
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
			types.AssetTaskContext
			TenantID        uint64   `json:"tenant_id"`
			KnowledgeID     string   `json:"knowledge_id"`
			ChunkID         string   `json:"chunk_id"`
			KnowledgeIDs    []string `json:"knowledge_ids"`
			ChunkIDs        []string `json:"chunk_ids"`
			SourceKBID      string   `json:"source_kb_id"`
			TargetKBID      string   `json:"target_kb_id"`
			TaskID          string   `json:"task_id"`
			Mode            string   `json:"mode"`
			KnowledgeBaseID string   `json:"knowledge_base_id"`
		}
		if err := json.Unmarshal(task.Payload(), &payload); err != nil {
			return next(ctx, task)
		}
		// Index cleanup owns per-chunk admission and durable-outbox completion,
		// including superseded no-ops; do not bypass its completion callback.
		if task.Type() == types.TypeIndexDelete {
			return next(ctx, task)
		}
		if task.Type() == types.TypeKnowledgeListReparse ||
			task.Type() == types.TypeKnowledgeMove || len(payload.Resources) != 0 {
			batch, ok := svc.GetRepository().(interface {
				AssetBatchTaskContext(
					context.Context, uint64, string, []string, []string, types.AssetTaskContext,
				) (context.Context, []string, []string, error)
			})
			if !ok {
				return types.ErrAssetTaskSuperseded
			}
			kb := payload.KnowledgeBaseID
			if task.Type() == types.TypeKnowledgeMove {
				kb = payload.SourceKBID
			}
			if task.Type() == types.TypeKnowledgeMove {
				payload.AssetTaskContext, payload.KnowledgeIDs = types.BindAssetMoveTask(payload.AssetTaskContext,
					payload.TenantID, payload.SourceKBID, payload.TargetKBID,
					payload.TaskID, payload.Mode, payload.KnowledgeIDs)
			}
			ids := payload.KnowledgeIDs
			if payload.KnowledgeID != "" {
				ids = []string{payload.KnowledgeID}
			}
			guarded, allowed, _, err := batch.AssetBatchTaskContext(ctx, payload.TenantID, kb,
				ids, payload.ChunkIDs, payload.AssetTaskContext)
			if errors.Is(err, types.ErrAssetTaskSuperseded) || errors.Is(err, types.ErrAssetNotVisible) {
				return nil
			}
			if err != nil {
				return err
			}
			if len(allowed) == 0 {
				return nil
			}
			if payload.KnowledgeID != "" {
				guarded = types.AssetTaskResourceContext(guarded, payload.KnowledgeID)
			}
			err = next(guarded, task)
			if errors.Is(err, types.ErrAssetTaskSuperseded) || errors.Is(err, types.ErrAssetNotVisible) {
				return nil
			}
			return err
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
