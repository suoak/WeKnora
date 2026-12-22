package repository

import (
	"context"
	"errors"
	"sort"
	"sync"

	"github.com/Tencent/WeKnora/internal/types"
)

// WikiReadDiagnostics keeps reason codes for the personal endpoint. Counts and unavailable source
// identifiers belong in an administrator's audit, never in retrieval output.
type WikiReadDiagnostics struct {
	mu       sync.Mutex
	reasons  map[string]bool
	internal map[WikiReadFailureMetadata]bool
}

// WikiReadFailureMetadata is operator-only. It never carries resource names,
// identifiers, counts or error text and must not enter retrieval responses.
type WikiReadFailureMetadata struct {
	Stage  string
	Reason string
}
type wikiReadDiagnosticsKey struct{}

// WithWikiReadDiagnostics shares diagnostics throughout one retrieval request.
func WithWikiReadDiagnostics(ctx context.Context) (context.Context, *WikiReadDiagnostics) {
	if d, ok := ctx.Value(wikiReadDiagnosticsKey{}).(*WikiReadDiagnostics); ok {
		return ctx, d
	}
	d := &WikiReadDiagnostics{reasons: map[string]bool{}, internal: map[WikiReadFailureMetadata]bool{}}
	return context.WithValue(ctx, wikiReadDiagnosticsKey{}, d), d
}

// RecordWikiReadFailure accepts only fixed server-owned labels. Public omission
// reasons and their opaque error presentation deliberately remain unchanged.
func RecordWikiReadFailure(ctx context.Context, stage, reason string) {
	switch stage {
	case "candidate", "seal", "source", "output", "authority":
	default:
		return
	}
	switch reason {
	case "candidate_unavailable", "missing_provenance", "invalid_provenance", "page_validation_failed",
		"unauthorized_source", "source_version_changed", "verification_required", "asset_unavailable":
	default:
		return
	}
	if d, ok := ctx.Value(wikiReadDiagnosticsKey{}).(*WikiReadDiagnostics); ok {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.internal == nil {
			d.internal = map[WikiReadFailureMetadata]bool{}
		}
		d.internal[WikiReadFailureMetadata{Stage: stage, Reason: reason}] = true
	}
}

// InternalFailures returns a bounded, stable metadata copy for operator traces,
// never the public PartialReasons projection.
func (d *WikiReadDiagnostics) InternalFailures() []WikiReadFailureMetadata {
	d.mu.Lock()
	defer d.mu.Unlock()
	result := make([]WikiReadFailureMetadata, 0, len(d.internal))
	for item := range d.internal {
		result = append(result, item)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Stage == result[j].Stage {
			return result[i].Reason < result[j].Reason
		}
		return result[i].Stage < result[j].Stage
	})
	return result
}

// RecordWikiReadReason records an omission without source identifiers or counts.
func RecordWikiReadReason(ctx context.Context, reason string) {
	if d, ok := ctx.Value(wikiReadDiagnosticsKey{}).(*WikiReadDiagnostics); ok {
		d.mu.Lock()
		d.reasons[reason] = true
		d.mu.Unlock()
	}
}

// Reasons returns a sorted copy of the observed reason codes.
func (d *WikiReadDiagnostics) Reasons() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	result := make([]string, 0, len(d.reasons))
	for reason := range d.reasons {
		result = append(result, reason)
	}
	sort.Strings(result)
	return result
}

type wikiVerificationFailure struct {
	reason string
	cause  error
}

func (e *wikiVerificationFailure) Error() string { return "wiki verification incomplete: " + e.reason }
func (e *wikiVerificationFailure) Unwrap() error { return e.cause }
func wikiVerificationError(reason string) error {
	return &wikiVerificationFailure{reason: reason, cause: ErrWikiMCPUnverified}
}

func wikiReadFailureReason(err error) string {
	var failure *wikiVerificationFailure
	if errors.As(err, &failure) {
		return failure.reason
	}
	return "verification_required"
}

func wikiInternalReadFailureReason(err error) string {
	if errors.Is(err, types.ErrAssetNotVisible) {
		return "asset_unavailable"
	}
	return wikiReadFailureReason(err)
}
