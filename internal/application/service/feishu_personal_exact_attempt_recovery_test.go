package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
)

// Stop at the first parser dependency. The consumer must settle only the
// newly allocated execution, even when the original root is still running.
func TestAttemptRecoveryExactResume(t *testing.T) {
	for _, mode := range []string{"running", "done", "refused"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			f, observed := closedExactResumeFixture(t)
			kid := observed.LogicalKnowledgeID
			t.Setenv("FEISHU_PERSONAL_EXACT_RECOVERY", "1")
			t.Setenv("FEISHU_PERSONAL_EXACT_RECOVERY_KNOWLEDGE_IDS", kid)
			require.NoError(t, f.db.AutoMigrate(&types.KnowledgeProcessingSpan{}))
			require.NoError(t, f.db.
				Exec("CREATE UNIQUE INDEX recovery_span ON knowledge_processing_spans(knowledge_id,"+
					" attempt, span_id)").Error)
			tracker := NewSpanTracker(repository.NewKnowledgeSpanRepository(f.db), nil)
			f.ks.spanTracker = tracker
			root, first, err := tracker.OpenAttempt(ctx, kid, "")
			require.NoError(t, err)
			require.Equal(t, 1, first)
			if mode == "done" {
				tracker.EndSpan(ctx, root, nil)
			}
			check := &personalExactPreflight{observed: observed, closed: true}
			_, err = f.p.checkExactPersonalSource(ctx, observed, false, check)
			require.NoError(t, err)
			require.NotNil(t, check.source)
			require.NoError(t, f.p.repo.QueueExactResume(ctx, observed, exactSourceReceipt(check.source),
				check.validate))
			preflight, err := f.p.preflightExactPersonalDocument(ctx, mustPersonalAttempt(t, f, observed.ID))
			require.NoError(t, err)
			owner, err := f.p.claimExactPreflight(ctx, preflight)
			require.NoError(t, err)
			var op types.TaskPendingOp
			require.NoError(t, f.db.Where("scope=? AND scope_id=?", types.KnowledgeDispatchScope, kid).Take(&op).Error)
			var intent types.KnowledgeDispatch
			require.NoError(t, json.Unmarshal(op.Payload, &intent))
			stop := errors.New("stop at tenant lookup")
			f.ks.tenantRepo = &quotaTenantRepo{err: stop}
			if mode == "refused" {
				f.ks.spanTracker = uploadAttemptErrorTracker{tracker}
			}
			err = f.p.processExactFirstCreateConsumer(ctx, intent.Task, owner, op.ID)
			require.ErrorIs(t, err, asynq.SkipRetry)
			status, _, _ := rootSpan(t, f.db, kid, first)
			if mode == "refused" {
				require.ErrorContains(t, err, "trace persistence unavailable")
				require.Equal(t, types.SpanStatusRunning, status)
				require.Equal(t, first, tracker.LatestAttempt(ctx, kid))
				return
			}
			require.ErrorIs(t, err, stop)
			require.Equal(t, mode, status)
			require.Equal(t, first+1, tracker.LatestAttempt(ctx, kid))
			status, code, _ := rootSpan(t, f.db, kid, first+1)
			require.Equal(t, types.SpanStatusFailed, status)
			require.Equal(t, "personal_exact_publication_failed", code)
		})
	}
}
