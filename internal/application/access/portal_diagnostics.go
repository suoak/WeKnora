package access

import (
	"context"
	"sync"

	"github.com/Tencent/WeKnora/internal/types"
)

type portalDiagnosticsKey struct{}

// Request-local only. No content, names or IDs of unavailable resources leave
// this collector. In particular, it is never a credential or a bypass flag.
type PortalDiagnostics struct {
	mu         sync.Mutex
	restricted map[string]bool
	truncated  bool
}

func recordWebPortalCandidateCap(ctx context.Context) {
	recordPortalRestriction(ctx, "web_candidate_cap")
	if d, ok := ctx.Value(portalDiagnosticsKey{}).(*PortalDiagnostics); ok {
		d.mu.Lock()
		d.truncated = true
		d.mu.Unlock()
	}
}

// Truncated reports an explicit Web candidate cap, without unavailable IDs or counts.
func (d *PortalDiagnostics) Truncated() bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.truncated
}

func WithPortalDiagnostics(ctx context.Context) (context.Context, *PortalDiagnostics) {
	if d, ok := ctx.Value(portalDiagnosticsKey{}).(*PortalDiagnostics); ok {
		return ctx, d
	}
	d := &PortalDiagnostics{restricted: map[string]bool{}}
	return context.WithValue(ctx, portalDiagnosticsKey{}, d), d
}

func recordPortalRestriction(ctx context.Context, kb string) {
	types.RecordLegacyReadExclusion(ctx)
	if d, ok := ctx.Value(portalDiagnosticsKey{}).(*PortalDiagnostics); ok {
		d.mu.Lock()
		d.restricted[kb] = true
		d.mu.Unlock()
	}
}

func (d *PortalDiagnostics) Partial() bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.restricted) > 0
}

// PortalPartialWarning describes incomplete authorized source coverage.
const PortalPartialWarning = "Partial knowledge scope: one or more sources require verification " +
	"or have been revoked and were excluded. Results do not cover all knowledge."
