package session

import (
	"context"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/common"
	"github.com/Tencent/WeKnora/internal/event"
)

func scopedPublicationFailureFields(
	ctx context.Context, err error, started, ended time.Time,
) map[string]interface{} {
	fields := event.PublicationContextDiagnostics(ctx, ended)
	fields["stage_ms"] = ended.Sub(started).Milliseconds()
	fields["cause_present"] = err != nil
	fields["cause_forbidden"] = errors.Is(err, access.ErrForbidden)
	fields["cause_unauthorized"] = errors.Is(err, access.ErrUnauthorized)
	fields["cause_deadline_exceeded"] = errors.Is(err, context.DeadlineExceeded)
	fields["cause_cancelled"] = errors.Is(err, context.Canceled)
	fields["uncommitted_phase_deadline"] = event.IsUncommittedPhaseDeadline(err)
	fields["parent_checkpoint"] = event.IsParentPublicationDeadline(ctx, err)
	fields["synthesis_evidence_checkpoint"] = event.IsSynthesisEvidenceDeadline(ctx, err)
	return fields
}

// stage is supplied only by the fixed call sites in scoped_stream.go. Neither
// error text, source material, identity nor message/session IDs are logged.
func logScopedPublicationFailure(ctx context.Context, stage string, started time.Time, err error, lockWait int64) {
	fields := scopedPublicationFailureFields(ctx, err, started, time.Now())
	fields["failed_stage"] = stage
	if lockWait >= 0 {
		fields["proof_lock_wait_ms"] = lockWait
	}
	common.PipelineWarn(context.Background(), "ScopedStream", "publication_guard_failed", fields)
}

func logScopedProofClear(ctx context.Context, started time.Time, err error) {
	fields := event.PublicationContextDiagnostics(ctx, time.Now())
	fields["clear_ms"] = time.Since(started).Milliseconds()
	fields["clear_failed"] = err != nil
	common.PipelineInfo(context.Background(), "ScopedStream", "proof_clear_end", fields)
}
