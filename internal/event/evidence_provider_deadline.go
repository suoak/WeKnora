package event

import "context"

// This terminal-only fact is distinct from the recoverable phase checkpoint.
// It is never synthesized from a dependency error or a diagnostic timestamp.
type evidenceProviderPhaseDeadline struct{ frame *publicationFrame }

func (*evidenceProviderPhaseDeadline) Error() string {
	return "evidence provider reached its ordinary publication phase deadline"
}

func (*evidenceProviderPhaseDeadline) Unwrap() error { return context.DeadlineExceeded }

// CheckEvidenceProviderPhaseDeadline is the provider's explicit server checkpoint
// after all live permissions and evidence stability checks have succeeded.
// Dependency failures must return before calling it, without reclassification.
func CheckEvidenceProviderPhaseDeadline(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	f, _ := ctx.Value(publicationKey{}).(*publicationFrame)
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.evidenceProviderPhaseExpired(ctx) {
		return nil
	}
	return &evidenceProviderPhaseDeadline{frame: f}
}

func (f *publicationFrame) evidenceProviderPhaseExpired(ctx context.Context) bool {
	deadline, bounded := ctx.Deadline()
	phaseDeadline, phaseBounded := f.phase.Deadline()
	// Only the ordinary phase's own standard deadline may establish this fact.
	// Synthesis timers, explicit cancellations and renewed-window causes differ.
	if !bounded || !phaseBounded || !deadline.Equal(phaseDeadline) ||
		!f.phaseOnly || f.writing || f.published || !deadlineReached(f.phase) ||
		f.phase.Err() != context.DeadlineExceeded || context.Cause(f.phase) != context.DeadlineExceeded ||
		ctx.Err() != context.DeadlineExceeded || context.Cause(ctx) != context.DeadlineExceeded {
		return false
	}
	for _, root := range []context.Context{f.parent, f.authority} {
		if root.Err() != nil || deadlineReached(root) {
			return false
		}
	}
	return true
}

// IsEvidenceProviderPhaseDeadline accepts only the exact same pending frame's
// explicit provider checkpoint. Bare, wrapped, joined and foreign facts fail.
func IsEvidenceProviderPhaseDeadline(ctx context.Context, err error) bool {
	result, ok := err.(*evidenceProviderPhaseDeadline)
	if !ok || result == nil || ctx == nil {
		return false
	}
	f, _ := ctx.Value(publicationKey{}).(*publicationFrame)
	if f == nil || result.frame != f {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.evidenceProviderPhaseExpired(ctx)
}
