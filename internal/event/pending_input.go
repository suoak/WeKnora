package event

import "context"

type (
	pendingInputFailureKey struct{}
	pendingInputDenialKey  struct{}
)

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

// WithPendingInputDenial carries an observed authorization denial, rather than
// the public Forbidden mapping of a producer's pending-input control failure.
func WithPendingInputDenial(ctx context.Context) context.Context {
	return context.WithValue(ctx, pendingInputDenialKey{}, true)
}

// HasPendingInputDenial reports trusted denial provenance without wire data.
func HasPendingInputDenial(ctx context.Context) bool {
	denied, _ := ctx.Value(pendingInputDenialKey{}).(bool)
	return denied
}
