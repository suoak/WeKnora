package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Tencent/WeKnora/internal/tracing/langfuse"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/hibiken/asynq"
)

type summaryKnowledgeBaseReader interface {
	GetKnowledgeBaseByID(ctx context.Context, id string) (*types.KnowledgeBase, error)
}

// ErrSummaryRefreshStale means the source chunks or metadata changed while a
// summary refresh was running. The caller should discard the result and leave
// the current summary_status untouched so a newer refresh can finish.
var ErrSummaryRefreshStale = errors.New("summary refresh superseded")

// summarySourceChanged reports whether chunk bodies or document metadata changed
// after a summary job captured its inputs. Database lookup failures are
// returned separately so callers do not treat transient read errors as stale
// work that can be silently discarded.
func summarySourceChanged(
	ctx context.Context,
	repo interfaces.KnowledgeRepository,
	chunkRepo interfaces.ChunkRepository,
	tenantID uint64,
	knowledgeID string,
	metadataVersion string,
	sourceChunks []*types.Chunk,
) (bool, error) {
	latestKnowledge, err := repo.GetKnowledgeByID(ctx, tenantID, knowledgeID)
	if err != nil {
		return false, err
	}
	if string(latestKnowledge.CustomMetadata) != metadataVersion {
		return true, nil
	}
	if consumer, exact := exactPersonalConsumerFrom(ctx); exact {
		return exactSummarySourceChanged(ctx, consumer, chunkRepo, tenantID, knowledgeID, sourceChunks)
	}
	for _, sourceChunk := range sourceChunks {
		latestChunk, getErr := chunkRepo.GetChunkByID(ctx, tenantID, sourceChunk.ID)
		if getErr != nil {
			return false, getErr
		}
		if latestChunk.ContentRevision != sourceChunk.ContentRevision ||
			latestChunk.IsEnabled != sourceChunk.IsEnabled {
			return true, nil
		}
	}
	return false, nil
}

// Revalidate the live personal source at each bounded read boundary, rather
// than repeating remote OAuth/file checks for every individual chunk. Parser
// fingerprints, disabled staging output and missing rows remain mandatory.
func exactSummarySourceChanged(
	ctx context.Context, consumer *exactPersonalConsumer, chunks interfaces.ChunkRepository,
	tenant uint64, knowledge string, source []*types.Chunk,
) (bool, error) {
	if tenant != consumer.source.tenant || knowledge != consumer.source.knowledge {
		return true, errPersonalExactDocument
	}
	for start := 0; start < len(source); start += 100 {
		batch := source[start:min(start+100, len(source))]
		if err := consumer.verifyParserChunks(batch); err != nil {
			return true, err
		}
		stale := false
		err := types.ReadExactWorkerPage(ctx, tenant, knowledge, consumer.source.kb,
			func(current context.Context) error {
				for _, original := range batch {
					latest, err := chunks.GetChunkByID(current, tenant, original.ID)
					if err != nil {
						return err
					}
					if latest == nil || latest.IsEnabled {
						stale = true
						return nil
					}
					if err := consumer.verifyParserChunks([]*types.Chunk{latest}); err != nil {
						return err
					}
				}
				return nil
			})
		if err != nil || stale {
			return true, err
		}
	}
	return false, nil
}

// restoreSummaryRefreshTenantInfo rebuilds the tenant context normally added
// by the HTTP authentication middleware. Summary refreshes run in an Asynq
// worker, and the retrieve-engine factory needs the full tenant configuration,
// not only TenantIDContextKey, when it reindexes the summary chunk.
func restoreSummaryRefreshTenantInfo(
	ctx context.Context,
	tenantRepo interfaces.TenantRepository,
	tenantID uint64,
) (context.Context, error) {
	if tenantRepo == nil {
		return ctx, fmt.Errorf("tenant repository is unavailable")
	}
	tenant, err := tenantRepo.GetTenantByID(ctx, tenantID)
	if err != nil {
		return ctx, fmt.Errorf("get tenant %d for summary refresh: %w", tenantID, err)
	}
	if tenant == nil {
		return ctx, fmt.Errorf("tenant %d not found for summary refresh", tenantID)
	}
	return context.WithValue(ctx, types.TenantInfoContextKey, tenant), nil
}

// enqueueSummaryRefresh marks an existing summary as queued and enqueues an
// independent refresh task. The pending status is written before Enqueue
// because the Lite executor may run the task synchronously inside Enqueue.
func enqueueSummaryRefresh(
	ctx context.Context,
	repo interfaces.KnowledgeRepository,
	taskEnqueuer interfaces.TaskEnqueuer,
	kbReader summaryKnowledgeBaseReader,
	tracker SpanTracker,
	knowledge *types.Knowledge,
) error {
	if knowledge == nil || knowledge.SummaryStatus == "" || knowledge.SummaryStatus == types.SummaryStatusNone {
		return nil
	}
	markFailed := func() {
		if repo != nil {
			_ = repo.UpdateKnowledgeColumn(ctx, knowledge.ID, "summary_status", types.SummaryStatusFailed)
		}
	}
	if repo == nil || taskEnqueuer == nil || kbReader == nil {
		markFailed()
		return fmt.Errorf("summary refresh dependencies are unavailable")
	}
	ordinaryManual := ordinaryManualTask(knowledge)
	if ordinaryManual && knowledge.ParseStatus != types.ParseStatusCompleted {
		// A queued or in-flight parse owns enrichment for an ordinary manual
		// revision that is not completed; refreshing it here would race that run.
		return ErrSummaryRefreshStale
	}
	kb, err := kbReader.GetKnowledgeBaseByID(ctx, knowledge.KnowledgeBaseID)
	if err != nil {
		markFailed()
		return err
	}
	if kb.SummaryModelID == "" {
		markFailed()
		return fmt.Errorf("summary model is not configured")
	}
	if tracker == nil {
		tracker = noopSpanTracker{}
	}
	language := types.LanguageFromContextOrDefault(ctx)
	version, managed, versionErr := knowledgeDerivedVersion(ctx, repo, knowledge.ID)
	if versionErr != nil {
		return versionErr
	}

	payload := types.SummaryGenerationPayload{
		TenantID:        knowledge.TenantID,
		KnowledgeBaseID: knowledge.KnowledgeBaseID,
		KnowledgeID:     knowledge.ID,
		Language:        language,
		Attempt:         tracker.LatestAttempt(ctx, knowledge.ID),
		Refresh:         true,
		SourceVersion:   version,
	}
	if ordinaryManual {
		manualVersion, manualSHA, ok := ordinaryManualRefreshProof(knowledge)
		if !ok {
			return ErrSummaryRefreshStale
		}
		payload.ManualVersion = manualVersion
		payload.ManualContentSHA256 = manualSHA
	}
	types.StampAssetTask(ctx, &payload)
	langfuse.InjectTracing(ctx, &payload)
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		markFailed()
		return err
	}
	task := asynq.NewTask(types.TypeSummaryGeneration, payloadBytes,
		asynq.Queue(types.QueueSummary), asynq.MaxRetry(3), asynq.Timeout(30*time.Minute))
	if !managed {
		_ = repo.UpdateKnowledgeColumn(ctx, knowledge.ID, "summary_status", types.SummaryStatusPending)
	}
	if _, err = taskEnqueuer.Enqueue(task); err != nil {
		markFailed()
		return err
	}
	return nil
}

// RequestKnowledgeSummaryRefresh enqueues an async summary refresh for
// documents that already have summary enrichment enabled.
func (s *knowledgeService) RequestKnowledgeSummaryRefresh(
	ctx context.Context, knowledgeID string,
) error {
	tenantID := types.MustTenantIDFromContext(ctx)
	knowledge, err := s.repo.GetKnowledgeByID(ctx, tenantID, knowledgeID)
	if err != nil {
		return err
	}
	ctx, _, err = s.beginDerivedSummary(ctx, knowledge.ID, knowledge.TenantID)
	if err != nil {
		return err
	}
	return enqueueSummaryRefresh(ctx, s.repo, s.task, s.kbService, s.tracker(), knowledge)
}
