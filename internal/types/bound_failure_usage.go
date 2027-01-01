package types

import "context"

// A package-private typed key cannot be injected through HTTP/JSON/header data.
// This value is accounting provenance only, never an authorization credential.
type (
	boundFailureUsageKey   struct{}
	boundFailureUsageValue struct{ cut *AgentUsageSettlement }
)

// WithBoundFailureUsageCut is called only after a handler has bound an engine
// cut by exact identity. Both storage and retrieval detach mutable usage.
// Even an explicitly nil value remains present and must fail identity checks.
func WithBoundFailureUsageCut(ctx context.Context, cut *AgentUsageSettlement) context.Context {
	return context.WithValue(ctx, boundFailureUsageKey{}, boundFailureUsageValue{CloneAgentUsageSettlement(cut)})
}

// BoundFailureUsageCut returns a detached cut and distinguishes an explicit nil cut from absence.
func BoundFailureUsageCut(ctx context.Context) (*AgentUsageSettlement, bool) {
	if ctx == nil {
		return nil, false
	}
	v, ok := ctx.Value(boundFailureUsageKey{}).(boundFailureUsageValue)
	return CloneAgentUsageSettlement(v.cut), ok
}
