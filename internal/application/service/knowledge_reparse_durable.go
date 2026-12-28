package service

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/hibiken/asynq"
	"gorm.io/gorm"
)

type exactReparseQueue interface {
	GetTaskInfo(string, string) (*asynq.TaskInfo, error)
}

type reparseContextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r reparseContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

// withReparseOriginal retains the verified directory/file handles throughout
// admission and cleanup. GET continues to use only the separate stat callback.
// Existing upload hashes are MD5; a SHA256 resource/file hash is also accepted.
// Neither missing hashes nor presence-only checks authorize a cleanup.
func (s *knowledgeService) withReparseOriginal(ctx context.Context, k *types.Knowledge, use func(string) error) error {
	return s.withReparseOriginalFile(ctx, k, func(proof string, _ *os.File) error { return use(proof) })
}

func (s *knowledgeService) withReparseOriginalFile(ctx context.Context, k *types.Knowledge, use func(
	string,
	*os.File,
) error,
) error {
	resolver, ok := s.storageResolver.(*StorageBackendService)
	if !ok || resolver == nil || k.Type != "file" || k.Channel != "web" || k.FileSize <= 0 || len(k.FileHash) != 32 &&
		len(k.FileHash) != 64 {
		return types.ErrReparseCleanupReview
	}
	return resolver.withReparseSourceFile(ctx, s.resourceCatalog, k, func(file *os.File, before os.FileInfo) error {
		if !before.Mode().IsRegular() || before.Size() != k.FileSize {
			return types.ErrReparseCleanupReview
		}
		oldHash, fullHash := md5.New(), sha256.New()
		n, err := io.Copy(io.MultiWriter(oldHash, fullHash), io.
			LimitReader(reparseContextReader{ctx, file}, k.FileSize+1))
		if err != nil {
			return fmt.Errorf("original source validation: %w", err)
		}
		if n != k.FileSize {
			return types.ErrReparseCleanupReview
		}
		expected := hex.EncodeToString(oldHash.Sum(nil))
		if len(k.FileHash) == 64 {
			expected = hex.EncodeToString(fullHash.Sum(nil))
		}
		if !strings.EqualFold(expected, k.FileHash) {
			return types.ErrReparseCleanupReview
		}
		after, err := file.Stat()
		if err != nil {
			return err
		}
		if !os.SameFile(before, after) || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
			return types.ErrReparseCleanupReview
		}
		binding, _ := json.Marshal([]any{
			k.TenantID, k.KnowledgeBaseID, k.ID, k.FilePath, k.FileHash, k.FileSize,
			hex.EncodeToString(fullHash.Sum(nil)),
		})
		digest := sha256.Sum256(binding)
		if err := use(hex.EncodeToString(digest[:]), file); err != nil {
			return err
		}
		after, err = file.Stat()
		if err != nil {
			return err
		}
		if !os.SameFile(before, after) || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
			return types.ErrReparseCleanupReview
		}
		return nil
	})
}

func (s *knowledgeService) reparseDurableOrdinary(
	ctx context.Context,
	k *types.Knowledge,
	kb *types.KnowledgeBase,
	overrides *types.KnowledgeProcessOverrides,
) (*types.Knowledge, error) {
	store, ok := s.repo.(interfaces.ReparseCleanupRepository)
	queue, queueOK := s.taskInspector.(exactReparseQueue)
	if !ok || !queueOK || s.task == nil || s.taskInspector == nil || k == nil || kb == nil {
		return nil, types.ErrReparseCleanupReview
	}
	if err := store.ReparseExecutionReady(ctx); err != nil {
		return nil, err
	}
	if k.Type != "file" || k.Channel != "web" || k.FilePath == "" || k.ParseStatus == types.ParseStatusDeleting {
		return nil, types.ErrReparseCleanupReview
	}
	// Changing processing configuration is not part of this cleanup receipt.
	// An unsupported request is refused before metadata or indexes change.
	stored, err := k.ProcessOverrides()
	if err != nil {
		return nil, err
	}
	if overrides != nil {
		a, _ := json.Marshal(overrides)
		b, _ := json.Marshal(stored)
		if !bytes.Equal(a, b) {
			return nil, types.ErrReparseCleanupReview
		}
	}
	effective := ResolveProcessConfig(kb, stored)
	if err := s.preflightReparseEngine(ctx, k, effective); err != nil {
		return nil, err
	}
	// Auxiliary table-summary fanout has no receipt in this protocol yet.
	if strings.EqualFold(k.FileType, "csv") || strings.EqualFold(k.FileType, "xls") ||
		strings.EqualFold(k.FileType, "xlsx") {
		return nil, types.ErrReparseCleanupReview
	}
	keyBytes, _ := json.Marshal([]any{
		types.PrivateKBReadUser(ctx), k.TenantID, k.KnowledgeBaseID, k.ID, k.FilePath,
		k.FileHash, k.FileSize, effective,
	})
	keyDigest := sha256.Sum256(keyBytes)
	key := hex.EncodeToString(keyDigest[:])
	ctx = types.WithReparseRequestKey(ctx, key)
	run, err := store.FindReparseCleanup(ctx, k, key)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	if err == nil {
		if run.State == "accounted" {
			if err := s.dispatchReparse(ctx, store, queue, run); err != nil {
				return nil, err
			}
			return s.repo.GetKnowledgeByID(types.WithLegacyReadScope(ctx), k.TenantID, k.ID)
		}
		if run.State != "prepared" && run.State != "external_done" {
			return nil, types.ErrReparseCleanupReview
		}
	} else {
		run = nil
	}
	// Full queue observation precedes admission, and no legacy cancel/dequeue
	// is issued. The SQL ownership fence handles the normal pending op race.
	if run == nil {
		busy, err := s.taskInspector.HasQueuedTasksForKnowledge(ctx, k.ID)
		if err != nil {
			return nil, err
		}
		if busy {
			return nil, types.ErrReparseCleanupReview
		}
		images, err := s.chunkService.GetRepository().ListImageInfoByKnowledgeIDs(ctx, k.TenantID, []string{k.ID})
		if err != nil {
			return nil, err
		}
		for _, image := range images {
			if strings.TrimSpace(image.ImageInfo) != "" && strings.TrimSpace(image.ImageInfo) != "[]" {
				return nil, types.ErrReparseCleanupReview
			}
		}
	}
	tenant, err := s.tenantRepo.GetTenantByID(ctx, k.TenantID)
	if err != nil {
		return nil, err
	}
	if tenant == nil || tenant.ID != k.TenantID {
		return nil, types.ErrReparseCleanupReview
	}
	ctx = context.WithValue(ctx, types.TenantInfoContextKey, tenant)
	var result *types.KnowledgeReparseCleanup
	err = s.withReparseOriginal(ctx, k, func(proof string) error {
		original := k
		if run == nil {
			attempt := s.tracker().LatestAttempt(ctx, k.ID)
			var err error
			run, err = store.PrepareReparseCleanup(ctx, k, attempt, proof)
			if err != nil {
				return err
			}
		} else {
			if run.SourceProof != proof || run.RequestKey != key {
				return types.ErrReparseCleanupReview
			}
			var saved types.Knowledge
			if json.Unmarshal(run.OriginalKnowledge, &saved) != nil {
				return types.ErrReparseCleanupReview
			}
			original = &saved
		}
		work := types.WithReparseCleanupOwner(types.WithAssetTaskFence(types.WithLegacyReadScope(ctx), k.ID,
			run.LifecycleVersion), run)
		if run.State == "prepared" {
			if err := store.TransitionReparseCleanup(work, run, "prepared", "external_started"); err != nil {
				return err
			}
			run.State = "external_started"
			// SQL is committed before this external operation. Any error or loss
			// leaves a durable started/review hold; this call is never repeated.
			if err := s.cleanupKnowledgeResources(work, original); err != nil {
				retain, cancel := context.WithTimeout(context.WithoutCancel(work), 5*time.Second)
				defer cancel()
				return errors.Join(err, store.TransitionReparseCleanup(retain, run, "external_started", "review"))
			}
			if err := store.TransitionReparseCleanup(work, run, "external_started", "external_done"); err != nil {
				return err
			}
			run.State = "external_done"
		}
		questionCount := effective.QuestionGenerationConfig.QuestionCount
		if questionCount <= 0 {
			questionCount = 3
		}
		payload := types.DocumentProcessPayload{
			TenantID: k.TenantID, KnowledgeID: k.ID,
			KnowledgeBaseID: k.KnowledgeBaseID, FilePath: k.FilePath, FileName: k.FileName,
			FileType: getFileType(k.FileName), EnableMultimodel: effective.EnableMultimodel,
			EnableQuestionGeneration: effective.QuestionGenerationConfig.Enabled, QuestionCount: questionCount,
			Language: types.LanguageFromContextOrDefault(ctx),
		}
		var err error
		result, err = store.FinalizeReparseCleanup(work, run, original, payload)
		return err
	})
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, types.ErrReparseCleanupReview
	}
	if err := s.dispatchReparse(ctx, store, queue, result); err != nil {
		return nil, err
	}
	return s.repo.GetKnowledgeByID(types.WithLegacyReadScope(ctx), k.TenantID, k.ID)
}

func (s *knowledgeService) dispatchReparse(
	ctx context.Context,
	store interfaces.ReparseCleanupRepository,
	queue exactReparseQueue,
	run *types.KnowledgeReparseCleanup,
) error {
	if run == nil || run.State != "accounted" || run.TaskID == "" || run.TaskQueue == "" || len(run.TaskPayload) == 0 {
		return types.ErrReparseCleanupReview
	}
	if run.ExecutionState == "claimed" || run.ExecutionState == "review" {
		return types.ErrReparseCleanupReview
	}
	if run.DispatchState == "received" {
		return nil
	}
	if run.DispatchState != "ready" {
		// This is only a transport lookup. Absence does not prove that an
		// earlier send was refused. No unknown delivery is enqueued again.
		info, err := queue.GetTaskInfo(run.TaskQueue, run.TaskID)
		if err != nil || info == nil {
			return errors.Join(types.ErrReparseCleanupReview, err)
		}
		if !matchesReparseDispatch(run, info) {
			return types.ErrReparseCleanupReview
		}
		if run.DispatchState == "sending" {
			return store.TransitionReparseDispatch(ctx, run, "sending", "queued")
		}
		return store.TransitionReparseDispatch(ctx, run, run.DispatchState, "queued")
	}
	// ready is a new send, unlike lookup/ACK of an existing transport fact.
	// Recheck the actual current backend/file, not just its saved SQL fields.
	work := types.WithReparseCleanupOwner(types.WithAssetTaskFence(types.WithLegacyReadScope(ctx), run.KnowledgeID,
		run.LifecycleVersion), run)
	k, err := s.repo.GetKnowledgeByID(work, run.TenantID, run.KnowledgeID)
	if err != nil {
		return err
	}
	if k == nil {
		return types.ErrReparseCleanupReview
	}
	return s.withReparseOriginal(work, k, func(proof string) error {
		if proof != run.SourceProof {
			return types.ErrReparseCleanupReview
		}
		return s.sendReparseIntent(work, store, run)
	})
}

func (s *knowledgeService) sendReparseIntent(
	ctx context.Context,
	store interfaces.ReparseCleanupRepository,
	run *types.KnowledgeReparseCleanup,
) error {
	if err := store.TransitionReparseDispatch(ctx, run, "ready", "sending"); err != nil {
		return err
	}
	// Stable ID, frozen bytes, and no automatic parser retry. A lost broker
	// result is recorded as unknown; even a duplicate-ID error is inspected.
	// The public enqueuer interface receives options explicitly. Asynq merges
	// these with task defaults; adapters need not inspect its private task opts.
	task := asynq.NewTask(types.TypeDocumentProcess, run.TaskPayload)
	opts := documentProcessTaskOptions(
		s.config, asynq.TaskID(run.TaskID), asynq.Queue(run.TaskQueue), asynq.MaxRetry(0),
	)
	info, sendErr := s.task.Enqueue(task, opts...)
	if sendErr == nil && matchesReparseDispatch(run, info) {
		return store.TransitionReparseDispatch(ctx, run, "sending", "queued")
	}
	retain, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	markErr := store.TransitionReparseDispatch(retain, run, "sending", "unknown")
	return errors.Join(types.ErrReparseCleanupReview, sendErr, markErr)
}

func matchesReparseDispatch(run *types.KnowledgeReparseCleanup, info *asynq.TaskInfo) bool {
	return run != nil && info != nil && info.ID == run.TaskID && info.Queue == run.TaskQueue &&
		info.Type == types.TypeDocumentProcess && bytes.Equal(info.Payload, run.TaskPayload)
}
