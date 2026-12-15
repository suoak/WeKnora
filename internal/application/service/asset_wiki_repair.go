package service

import (
	"context"
	"fmt"
	"strings"

	"github.com/Tencent/WeKnora/internal/agent"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
)

// Durable page repair identities survive a lost Redis trigger and do not own
// a parse slot. The existing ingest consumer re-proves all contributing sources
// and resolves the exact hold only alongside its replacement page transaction.
func dispatchAssetWikiRepairs(ctx context.Context, db *gorm.DB, task interfaces.TaskEnqueuer) {
	if task == nil {
		return
	}
	var scopes []struct {
		TenantID uint64
		ScopeID  string
	}
	err := db.WithContext(ctx).Table("task_pending_ops p").Select("p.tenant_id,p.scope_id").
		Joins("JOIN knowledge_bases kb ON kb.id=p.scope_id AND kb.tenant_id=p.tenant_id AND kb.deleted_at IS NULL").
		Where("p.scope='wiki_asset_repair' AND p.task_type='wiki:ingest' AND " +
			"p.op IN ('repair','reconciled','repaired')").
		Where("EXISTS(SELECT 1 FROM task_pending_ops live WHERE " +
			"live.tenant_id=p.tenant_id AND live.scope_id=p.scope_id AND " +
			"live.scope='knowledge_base' AND live.task_type='wiki:ingest')").
		Group("p.tenant_id,p.scope_id").Order("p.tenant_id,p.scope_id").Limit(100).Scan(&scopes).Error
	if err != nil {
		logger.Warnf(ctx, "asset Wiki repair dispatch scan failed: %v", err)
		return
	}
	for _, scope := range scopes {
		if err := enqueueWikiIngestTrigger(ctx, task, scope.TenantID, scope.ScopeID); err != nil {
			logger.Warnf(ctx, "asset Wiki repair trigger failed: %v", err)
		}
		if err := RearmWikiFinalize(
			ctx,
			task,
			repository.NewTaskPendingOpsRepository(db),
			nil,
			WikiIngestPayload{
				TenantID:        scope.TenantID,
				KnowledgeBaseID: scope.ScopeID,
			},
		); err != nil {
			logger.Warnf(ctx, "asset Wiki finalize trigger failed: %v", err)
		}
	}
}

func (s *wikiIngestService) rebuildAssetWikiIndex(
	ctx context.Context,
	model chat.Chat,
	payload WikiIngestPayload,
	lang,
	instructions string,
) (
	bool,
	error,
) {
	pages, ok := s.wikiService.(*wikiPageService)
	if !ok {
		return false, nil
	}
	target, held, err := repository.WikiAssetIndexTarget(ctx, pages.repo, payload.KnowledgeBaseID)
	if err != nil || !held {
		return held, err
	}
	if target == nil {
		return true, nil
	} // human/unknown body stays held; unrelated finalize can finish
	inputs, sources, err := repository.WikiAssetIndexInputs(ctx, pages.repo, payload.KnowledgeBaseID)
	if err != nil {
		return true, err
	}
	if len(inputs) == 0 || len(sources) == 0 {
		return true, nil
	}
	var summaries strings.Builder
	for _, input := range inputs {
		fmt.Fprintf(
			&summaries,
			"<document>\n<title>%s</title>\n<summary>%s</summary>\n</document>\n",
			input.Title,
			input.Summary,
		)
	}
	ctx, _ = repository.StartWikiInputTrace(ctx, sources...)
	usage := withWikiModelUsage(
		ctx,
		types.ModelUsageOperationWikiGeneration,
		"index_intro",
		payload.KnowledgeBaseID,
		[]string{
			target.ID,
			fmt.Sprint(target.Version),
		},
		sources,
	)
	answer, err := s.generateWithTemplate(
		usage,
		model,
		agent.WikiIndexIntroPrompt,
		map[string]string{
			"DocumentSummaries":  summaries.String(),
			"Language":           lang,
			"CustomInstructions": instructions,
			"InstructionScope":   "wiki_content",
		},
	)
	if err != nil {
		return true, err
	}
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return true, repository.ErrWikiMCPUnverified
	}
	target.Content, target.Summary, target.SourceRefs = answer, answer, sources
	_, err = pages.CreatePage(types.WithWikiEditSource(ctx, types.WikiEditSourcePipeline), target)
	return true, err
}
