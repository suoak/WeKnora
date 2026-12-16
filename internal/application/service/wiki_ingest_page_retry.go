package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/models/physicalcall"
	"github.com/Tencent/WeKnora/internal/tracing/langfuse"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/wiki/tableguard"
	"github.com/hibiken/asynq"
)

const (
	// wikiPageConflictMaxAttempts 包含首次归并，耗尽后沿用文档级持久重试。
	wikiPageConflictMaxAttempts = 3
	// wikiPageConflictRetryDelay 只用于页面写冲突，避免立即反复争抢同一页。
	wikiPageConflictRetryDelay = 100 * time.Millisecond
)

var errWikiPageSourceChanged = errors.New("wiki page sources changed before write")

type (
	wikiRowRefusalTrackerKey struct{}
	wikiRowCorrectionKey     struct{}

	wikiRowRefusalTracker struct {
		priorCheckpointKey string
	}
	wikiRowCorrectionState struct {
		priorRefusedKey string
	}
)

func withWikiRowRefusalTracker(ctx context.Context) (context.Context, *wikiRowRefusalTracker) {
	tracker := &wikiRowRefusalTracker{}
	return context.WithValue(ctx, wikiRowRefusalTrackerKey{}, tracker), tracker
}

func recordWikiRowRefusalKey(ctx context.Context, key string) {
	if key == "" {
		return
	}
	if tracker, ok := ctx.Value(wikiRowRefusalTrackerKey{}).(*wikiRowRefusalTracker); ok && tracker != nil {
		tracker.priorCheckpointKey = key
	}
}

func withWikiRowCorrection(ctx context.Context, priorRefusedKey string) context.Context {
	return context.WithValue(ctx, wikiRowCorrectionKey{}, wikiRowCorrectionState{
		priorRefusedKey: priorRefusedKey,
	})
}

func wikiRowCorrectionFromContext(ctx context.Context) (wikiRowCorrectionState, bool) {
	state, ok := ctx.Value(wikiRowCorrectionKey{}).(wikiRowCorrectionState)
	return state, ok
}

func buildWikiRowCorrectionPrompt(approvedContent string) string {
	storedRows := wikiWriteUniqueRowIdentityCount(approvedContent)
	return fmt.Sprintf(
		"Your previous rewrite dropped table rows that exist in <existing_page_content> "+
			"(which currently contains %d distinct table row identities). "+
			"Preserve ALL existing table rows and their first-column subject identifiers verbatim from "+
			"<existing_page_content>, "+
			"and merge only the newly supported additions from <new_information> "+
			"without dropping or truncating existing rows.",
		storedRows,
	)
}

func isWikiConflictRetryError(err error) bool {
	return errors.Is(err, repository.ErrWikiMCPInputsChanged) ||
		errors.Is(err, repository.ErrWikiPageConflict)
}

func wikiConflictErrorClass(err error) string {
	if errors.Is(err, repository.ErrWikiMCPInputsChanged) {
		return "input_snapshot_changed"
	}
	if errors.Is(err, repository.ErrWikiPageConflict) {
		return "page_version_conflict"
	}
	return "conflict_retry"
}

func (s *wikiIngestService) wikiPageTableProtectionAllowsCorrection(
	ctx context.Context,
	kbID string,
	tenantID uint64,
	batchCtx *WikiBatchContext,
) bool {
	if batchCtx != nil && batchCtx.StrictTables {
		return false
	}
	if pages, ok := s.wikiService.(*wikiPageService); ok {
		protection, err := repository.WikiKBTableProtection(ctx, pages.repo, tenantID, kbID)
		if err != nil {
			return false
		}
		return protection == "" || protection == "row_identity"
	}
	if s.kbService != nil {
		kb, err := s.kbService.GetKnowledgeBaseByIDOnly(
			types.WithLegacyKBAdminMetadata(ctx, kbID), kbID,
		)
		if err != nil || kb == nil {
			return false
		}
		if kb.WikiConfig != nil && kb.WikiConfig.TableProtection != "" &&
			kb.WikiConfig.TableProtection != "row_identity" {
			return false
		}
	}
	return true
}

func (s *wikiIngestService) canAttemptWikiRowRefusalCorrection(
	ctx context.Context,
	kbID string,
	tenantID uint64,
	updates []SlugUpdate,
	batchCtx *WikiBatchContext,
	err error,
) bool {
	if !wikiPageRecoveryEnabled() || ctx.Err() != nil {
		return false
	}
	if !errors.Is(err, ErrWikiWriteDroppedTableRows) {
		return false
	}
	if errors.Is(err, physicalcall.ErrOutcomeUnknown) ||
		errors.Is(err, physicalcall.ErrLedgerUnavailable) ||
		errors.Is(err, tableguard.ErrChanged) ||
		errors.Is(err, tableguard.ErrUnsupported) ||
		errors.Is(err, repository.ErrWikiCheckpointBusy) ||
		errors.Is(err, repository.ErrWikiCheckpointConflict) ||
		errors.Is(err, repository.ErrWikiMCPInputsChanged) ||
		errors.Is(err, repository.ErrWikiMCPUnverified) ||
		errors.Is(err, repository.ErrWikiPageConflict) {
		return false
	}
	if types.WikiShrinkAllowedFromContext(ctx) {
		return false
	}
	source := types.WikiEditSourceFromContext(ctx)
	if source == types.WikiEditSourceUser || source == types.WikiEditSourceRevert {
		return false
	}
	hasAdditions := false
	for _, u := range updates {
		if u.DerivedRefresh || u.Type == "retract" || u.Type == "retractStale" || u.Type == "summary" {
			return false
		}
		if u.Type == types.WikiPageTypeEntity || u.Type == types.WikiPageTypeConcept {
			hasAdditions = true
		}
	}
	if !hasAdditions {
		return false
	}
	return s.wikiPageTableProtectionAllowsCorrection(ctx, kbID, tenantID, batchCtx)
}

func (s *wikiIngestService) releaseOwnedConflictClaims(
	ctx context.Context,
	payload WikiIngestPayload,
	ids []int64,
	claimOwnership map[int64]time.Time,
) error {
	if s.pendingRepo == nil || len(ids) == 0 {
		return nil
	}
	if releaser, ok := s.pendingRepo.(wikiOwnedClaimReleaser); ok {
		if len(claimOwnership) == 0 {
			return nil
		}
		subset := make(map[int64]time.Time, len(ids))
		for _, id := range ids {
			if stamp, ok := claimOwnership[id]; ok && !stamp.IsZero() {
				subset[id] = stamp
			}
		}
		if len(subset) == 0 {
			return nil
		}
		_, err := releaseAbortedWikiClaims(ctx, releaser, payload, subset)
		return err
	}
	releaseCtx, releaseCancel := wikiIngestCleanupContext(ctx)
	defer releaseCancel()
	return s.pendingRepo.ReleaseByIDs(releaseCtx, ids)
}

func (s *wikiIngestService) scheduleConflictFollowUp(
	ctx context.Context,
	payload WikiIngestPayload,
	delay time.Duration,
) bool {
	if payload.RecoveryPlanID != "" || s.task == nil {
		return false
	}
	if delay < wikiFollowUpDelay {
		delay = wikiFollowUpDelay
	}
	payload.KnowledgeID = ""
	langfuse.InjectTracing(ctx, &payload)
	b, _ := json.Marshal(payload)
	id := "wiki-conflict-backoff-" + payload.KnowledgeBaseID
	if current, _ := asynq.GetTaskID(ctx); current == id {
		id += "-next"
	}
	t := asynq.NewTask(types.TypeWikiIngest, b,
		asynq.Queue(types.QueueWiki),
		asynq.MaxRetry(wikiIngestMaxRetry),
		asynq.Timeout(60*time.Minute),
		asynq.ProcessIn(delay),
		asynq.TaskID(id),
	)
	if _, err := s.task.Enqueue(t); err != nil {
		if errors.Is(err, asynq.ErrTaskIDConflict) || errors.Is(err, asynq.ErrDuplicateTask) {
			return true
		}
		logger.Warnf(ctx, "wiki ingest: conflict backoff follow-up enqueue failed: %v", err)
		return false
	}
	return true
}

// waitWikiPageConflictRetry 在两次归并之间退避；取消后不能继续调用模型。
func waitWikiPageConflictRetry(ctx context.Context, attempt int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	timer := time.NewTimer(time.Duration(attempt) * wikiPageConflictRetryDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// wikiPageRetryContext 保留本批提取和目录计划，但刷新归并时使用的页标题和摘要缓存。
// 新缓存只属于当前页，不能清空其他并发页面正在使用的批次缓存。
func (s *wikiIngestService) wikiPageRetryContext(kbID string, previous *WikiBatchContext) *WikiBatchContext {
	fresh := s.newWikiBatchContext(kbID, nil)
	if previous == nil {
		return fresh
	}
	// identityClaims/identityPages 含 sync.Map，不能复制已使用的批次上下文。
	fresh.ContentInstructions = previous.ContentInstructions
	fresh.ExtractionInstructions = previous.ExtractionInstructions
	fresh.ExtractionGranularity = previous.ExtractionGranularity
	fresh.PlannedFolderPath = previous.PlannedFolderPath
	return fresh
}

// checkWikiPageRetrySources 拦截模型调用期间发生的取消或来源删除。
// 此时整页结果已包含旧贡献，不能只删引用后继续保存；保留原任务等待重新处理。
func (s *wikiIngestService) checkWikiPageRetrySources(ctx context.Context, kbID string, updates []SlugUpdate) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	live, err := s.filterLiveUpdates(ctx, kbID, updates)
	if err != nil {
		return err
	}
	if len(live) != len(updates) {
		return errWikiPageSourceChanged
	}
	return ctx.Err()
}
