package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/agent"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

// Durable page repair identities survive a lost Redis trigger and do not own
// a parse slot. The existing ingest consumer re-proves all contributing sources
// and resolves the exact hold only alongside its replacement page transaction.
func dispatchAssetWikiRepairs(
	ctx context.Context, db *gorm.DB, task interfaces.TaskEnqueuer, clients ...*redis.Client,
) {
	if task == nil {
		return
	}
	var client *redis.Client
	if len(clients) > 0 {
		client = clients[0]
	}
	wakes, err := repository.ClaimWikiAssetRepairWakes(ctx, db, time.Now().UTC(), 100)
	if err != nil {
		logger.Warnf(ctx, "asset Wiki repair dispatch scan failed: %v", err)
	}
	if ctx.Err() != nil {
		return
	}
	grouped := map[string]repository.WikiAssetRepairWake{}
	var order []string
	for _, wake := range wakes {
		key := fmt.Sprintf("%d:%s", wake.TenantID, wake.KBID)
		prior, exists := grouped[key]
		if !exists {
			order = append(order, key)
		} else {
			wake.Ingest, wake.Finalize = wake.Ingest || prior.Ingest, wake.Finalize || prior.Finalize
			if prior.Retry > wake.Retry {
				wake.ReceiptID, wake.Retry = prior.ReceiptID, prior.Retry
			}
		}
		grouped[key] = wake
	}
	for _, key := range order {
		wake := grouped[key]
		if wake.Ingest {
			if err := enqueueWikiIngestTrigger(ctx, task, wake.TenantID, wake.KBID); err != nil {
				logger.Warnf(ctx, "asset Wiki repair trigger failed: %v", err)
			}
		}
		if !wake.Finalize {
			continue
		}
		payload := WikiIngestPayload{TenantID: wake.TenantID, KnowledgeBaseID: wake.KBID}
		if wake.Retry > 0 && client == nil {
			// No Redis client is exposed by lifecycle/housekeeping composition.
			// A bounded durable retry ID preserves archived deliveries and avoids
			// colliding forever with their canonical finalize task identity.
			raw, marshalErr := json.Marshal(payload)
			if marshalErr != nil {
				logger.Warnf(ctx, "asset Wiki finalize payload failed: %v", marshalErr)
				continue
			}
			_, err = task.Enqueue(asynq.NewTask(types.TypeWikiFinalize, raw),
				asynq.Queue(types.QueueWiki), asynq.MaxRetry(wikiIngestMaxRetry),
				asynq.Timeout(30*time.Minute), asynq.ProcessIn(wikiFinalizeDelay),
				asynq.TaskID(fmt.Sprintf("wiki-asset-finalize-%d-%d", wake.ReceiptID, wake.Retry)))
		} else {
			err = RearmWikiFinalize(ctx, task, repository.NewTaskPendingOpsRepository(db), client, payload)
		}
		if err != nil && !errors.Is(err, asynq.ErrTaskIDConflict) && !errors.Is(err, asynq.ErrDuplicateTask) {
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
	output, err := repository.ParseWikiAssetIndexReconstructionOutput(ctx, answer)
	if err != nil {
		return true, err
	}
	_, target.Title, target.Aliases, _, _ = output.Values()
	ctx, err = repository.WithParsedWikiAssetReconstruction(ctx, target, output)
	if err != nil {
		return true, err
	}
	_, err = pages.CreatePage(types.WithWikiEditSource(ctx, types.WikiEditSourcePipeline), target)
	return true, err
}
