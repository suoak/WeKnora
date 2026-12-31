package event

import "context"

type pendingInputFailureKey struct{}

// WithPendingInputFailure carries server-verified control failure provenance to
// the bound QA teardown. It is never serialized or inferred from error text.
func WithPendingInputFailure(ctx context.Context) context.Context {
	return context.WithValue(ctx, pendingInputFailureKey{}, true)
}

// HasPendingInputFailure reports only the server-owned failure capability.
func HasPendingInputFailure(ctx context.Context) bool {
	marked, _ := ctx.Value(pendingInputFailureKey{}).(bool)
	return marked
}
