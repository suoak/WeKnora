package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
)

// Inject failure at the real INSERT, before any root can commit.
const refuseRecoveryRoot = `CREATE TRIGGER refuse_root BEFORE INSERT ON knowledge_processing_spans
WHEN NEW.kind='root' AND NEW.attempt>1 BEGIN SELECT RAISE(ABORT, 'root refused'); END`

func TestAttemptRecoveryDocument(t *testing.T) {
	for _, mode := range []string{"legacy", "stamped", "refused"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			tracker, db := setupSpanTrackerTest(t)
			k := processingKnowledge()
			k.ParseStatus, k.FileName, k.FileType = types.ParseStatusPending, "a.png", "png"
			repo := &embedFailureKnowledgeRepo{knowledge: k}
			s := &knowledgeService{
				repo:        repo,
				kbService:   &reparseFailureKBService{kb: &types.KnowledgeBase{ID: "kb-1", TenantID: 1}},
				tenantRepo:  &quotaTenantRepo{tenant: &types.Tenant{ID: 1, Status: "active"}},
				spanTracker: tracker,
			}
			_, n, err := tracker.OpenAttempt(ctx, k.ID, "")
			require.NoError(t, err)
			require.Equal(t, 1, n)
			payload := types.DocumentProcessPayload{
				TenantID: 1, KnowledgeID: k.ID, KnowledgeBaseID: "kb-1",
				FilePath: k.FilePath, FileName: k.FileName, FileType: k.FileType,
			}
			if mode == "stamped" {
				ctx = types.WithTaskRetryMetadata(ctx, 1, 3)
				payload.Attempt = n
			}
			if mode != "legacy" {
				require.NoError(t, db.Exec(refuseRecoveryRoot).Error)
			}
			body, err := json.Marshal(payload)
			require.NoError(t, err)
			err = s.ProcessDocument(ctx, asynq.NewTask(types.TypeDocumentProcess, body))
			if mode == "refused" {
				require.ErrorContains(t, err, "root refused")
				require.Empty(t, repo.updates)
				require.Equal(t, 1, tracker.LatestAttempt(ctx, k.ID))
				status, _, _ := rootSpan(t, db, k.ID, 1)
				require.Equal(t, types.SpanStatusRunning, status)
				return
			}
			require.NoError(t, err)
			if mode == "legacy" {
				status, _, _ := rootSpan(t, db, k.ID, 1)
				require.Equal(t, types.SpanStatusRunning, status)
				n++
			}
			require.Equal(t, n, tracker.LatestAttempt(ctx, k.ID))
			status, code, _ := rootSpan(t, db, k.ID, n)
			require.Equal(t, types.SpanStatusFailed, status)
			require.Equal(t, "DOCUMENT_VALIDATION_FAILED", code)
		})
	}
}

func TestAttemptRecoveryManual(t *testing.T) {
	ctx := manualLifecycleContext(t)
	tracker, db := setupSpanTrackerTest(t)
	k := manualReparseKnowledge()
	k.ParseStatus = types.ParseStatusPending
	repo := &manualLifecycleRepo{knowledge: k}
	s := &knowledgeService{
		repo:        repo,
		kbService:   &reparseFailureKBService{kb: &types.KnowledgeBase{ID: "kb-1", TenantID: 7}},
		tenantRepo:  &manualLifecycleTenantRepo{tenant: &types.Tenant{ID: 7, Status: "active"}},
		spanTracker: tracker,
	}
	body, err := json.Marshal(types.ManualProcessPayload{
		TenantID: 7, KnowledgeID: k.ID, KnowledgeBaseID: "kb-1", Content: "   ", ManualVersion: 1,
	})
	require.NoError(t, err)
	task := asynq.NewTask(types.TypeManualProcess, body)
	_, _, err = tracker.OpenAttempt(ctx, k.ID, "")
	require.NoError(t, err)
	require.NoError(t, db.Exec(refuseRecoveryRoot).Error)
	require.ErrorContains(t, s.ProcessManualUpdate(ctx, task), "root refused")
	require.Zero(t, repo.updateCalls)
	require.Zero(t, repo.columnCalls)
	require.NoError(t, db.Exec("DROP TRIGGER refuse_root").Error)
	require.NoError(t, s.ProcessManualUpdate(ctx, task))
	status, _, _ := rootSpan(t, db, k.ID, 1)
	require.Equal(t, types.SpanStatusRunning, status)
	status, code, _ := rootSpan(t, db, k.ID, 2)
	require.Equal(t, types.SpanStatusFailed, status)
	require.Equal(t, "MANUAL_PROCESSING_FAILED", code)
}

func TestAttemptRecoveryReparse(t *testing.T) {
	for _, mode := range []string{"running", "failed", "refused"} {
		t.Run(mode, func(t *testing.T) {
			h := newReparseHarness(t, types.ParseStatusProcessing)
			tracker, db := setupSpanTrackerTest(t)
			h.svc.spanTracker = tracker
			root, _, err := tracker.OpenAttempt(h.ctx, h.original.ID, "")
			require.NoError(t, err)
			if mode == "failed" {
				tracker.FailSpan(h.ctx, root, "FAILED", "prior failure", nil)
			}
			if mode == "refused" {
				require.NoError(t, db.Exec(refuseRecoveryRoot).Error)
			}
			_, err = h.svc.ReparseKnowledge(h.ctx, h.original.ID, nil)
			if mode == "refused" {
				require.ErrorContains(t, err, "root refused")
				require.Empty(t, h.tasks.payloads)
				require.Equal(t, 1, tracker.LatestAttempt(h.ctx, h.original.ID))
				return
			}
			require.NoError(t, err)
			require.Len(t, h.tasks.payloads, 1)
			require.Equal(t, 2, h.tasks.payloads[0].Attempt)
			status, _, _ := rootSpan(t, db, h.original.ID, 1)
			require.Equal(t, mode, status)
		})
	}
}

func TestAttemptRecoveryEndSpanEvidence(t *testing.T) {
	for _, mode := range []string{"upsert_failed", "running_child"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			tracker, db := setupSpanTrackerTest(t)
			repo := repository.NewKnowledgeSpanRepository(db)
			root, n, err := tracker.OpenAttempt(ctx, "kid", "")
			require.NoError(t, err)
			var child *Span
			if mode == "upsert_failed" {
				require.NoError(t, db.Exec(`CREATE TRIGGER refuse_end BEFORE UPDATE ON knowledge_processing_spans
BEGIN SELECT RAISE(ABORT, 'end refused'); END`).Error)
			} else {
				child = tracker.BeginStage(ctx, "kid", n, types.StagePostProcess, nil)
				require.NotNil(t, child)
			}
			tracker.EndSpan(ctx, root, nil)
			saved, err := repo.GetSpan(ctx, "kid", n, root.SpanID)
			require.NoError(t, err)
			require.NotNil(t, saved)
			if child == nil {
				require.Equal(t, types.SpanStatusRunning, saved.Status)
				require.Nil(t, saved.FinishedAt)
			} else {
				require.Equal(t, types.SpanStatusDone, saved.Status)
				require.NotNil(t, saved.FinishedAt)
				stage, err := repo.GetSpan(ctx, "kid", n, child.SpanID)
				require.NoError(t, err)
				require.NotNil(t, stage)
				require.Equal(t, root.SpanID, stage.ParentSpanID)
				require.Equal(t, types.SpanStatusRunning, stage.Status)
				require.Nil(t, stage.FinishedAt)
			}
			before, err := repo.ListByAttempt(ctx, "kid", n)
			require.NoError(t, err)
			_, next, err := tracker.OpenAttempt(ctx, "kid", "")
			require.NoError(t, err)
			require.Equal(t, 2, next)
			after, err := repo.ListByAttempt(ctx, "kid", n)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}
