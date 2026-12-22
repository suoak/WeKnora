package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/common/wikilock"
	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
)

func (s *wikiIngestService) withGenerationLease(
	ctx context.Context, task *asynq.Task, fn func(context.Context, *asynq.Task) error,
) error {
	var payload WikiIngestPayload
	if err := json.Unmarshal(task.Payload(), &payload); err != nil {
		return err
	}
	required, err := s.workerWikiProofRequired(ctx, payload.KnowledgeBaseID)
	if err != nil {
		return err
	}
	if !required {
		return fn(ctx, task)
	}
	run := func(locked context.Context) error {
		if payload.RecoveryPlanID == "" {
			if pages, ok := s.wikiService.(*wikiPageService); ok {
				fenced, err := repository.WikiBoundedSourceBlockFence(locked, pages.repo, payload.KnowledgeBaseID)
				if err != nil {
					return err
				}
				if fenced {
					return fmt.Errorf("wiki source review retains unselected claims: %w", asynq.SkipRetry)
				}
			}
		}
		// Reviewed deliveries never own unrelated KB claims. Their exact SQL
		// operation must remain unclaimed until the plan-specific admission.
		if s.redisClient != nil && payload.RecoveryPlanID == "" &&
			(task.Type() == wikiTaskType || task.Type() == "wiki:finalize") {
			if recovery, ok := s.pendingRepo.(interface {
				RecoverWikiClaimsForGeneration(context.Context, uint64, string) (int64, error)
			}); ok {
				_, err := recovery.RecoverWikiClaimsForGeneration(locked, payload.TenantID, payload.KnowledgeBaseID)
				if err != nil {
					return err
				}
			}
		}
		return fn(locked, task)
	}
	err = withWorkerWikiGenerationLease(ctx, s.redisClient, payload.KnowledgeBaseID, run)
	if errors.Is(err, ErrWikiIngestConcurrent) && s.coalesceWikiGenerationWait(ctx, task, payload, time.Now()) {
		s.releaseFollowUpTask(ctx, payload.KnowledgeBaseID)
		return nil
	}
	return err
}

// Bound acquisition only. Waiting behind one KB must not occupy every worker
// or consume the model-call timeout before this task can claim any work.
// Once acquired, the original renewable lease and parent lifetime apply.
func withWorkerWikiGenerationLease(
	ctx context.Context, client *redis.Client, kb string, fn func(context.Context) error,
) error {
	leaseCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := time.AfterFunc(100*time.Millisecond, func() { cancel(ErrWikiIngestConcurrent) })
	defer timer.Stop()
	err := wikilock.With(leaseCtx, client, kb, func(locked context.Context) error {
		if !timer.Stop() {
			return ErrWikiIngestConcurrent
		}
		if client != nil {
			done := make(chan struct{})
			stop := context.AfterFunc(locked, func() {
				defer close(done)
				_ = wikilock.ReleaseCanceledWorker(locked, kb)
			})
			defer func() {
				if !stop() {
					<-done
				}
			}()
		}
		return fn(locked)
	})
	if ctx.Err() == nil && errors.Is(context.Cause(leaseCtx), ErrWikiIngestConcurrent) {
		return ErrWikiIngestConcurrent
	}
	return err
}

// ProcessWikiIngest holds the same lease as finalize and historical reset.
func (s *wikiIngestService) ProcessWikiIngest(ctx context.Context, task *asynq.Task) error {
	return s.withGenerationLease(ctx, task, func(locked context.Context, task *asynq.Task) error {
		lifecycle := &wikiClaimLifecycle{}
		defer lifecycle.finish()
		return s.processWikiIngest(context.WithValue(locked, wikiClaimLifecycleKey{}, lifecycle), task)
	})
}

// ProcessWikiFinalize cannot invalidate another batch's generation proof.
func (s *wikiIngestService) ProcessWikiFinalize(ctx context.Context, task *asynq.Task) error {
	return s.withGenerationLease(ctx, task, s.processWikiFinalize)
}
