package service

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

type webSearchDiagnosticKey struct{}

// WithWebDocumentSearchDiagnostics installs server-only synthetic test tracing.
// Only a fixed stage and error class are emitted: never error text, IDs, bodies,
// provider settings or credentials. HTTP requests cannot manufacture callbacks.
func WithWebDocumentSearchDiagnostics(ctx context.Context, observe func(string, string)) context.Context {
	return context.WithValue(ctx, webSearchDiagnosticKey{}, observe)
}

func observeWebSearchFailure(ctx context.Context, stage string, err error) {
	observe, _ := ctx.Value(webSearchDiagnosticKey{}).(func(string, string))
	if observe == nil {
		return
	}
	class := "other"
	var state interface{ SQLState() string }
	switch {
	case err == nil:
		class = "invalid_result"
	case access.IsWebKnowledgeAuthorizationDenial(err), errors.Is(err, access.ErrDocumentFilterDenied):
		class = "policy_denied"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		class = "context_expired"
	case errors.Is(err, types.ErrExactDocumentScope):
		class = "exact_scope_denied"
	case errors.Is(err, types.ErrLegacySourceRestricted):
		class = "source_denied"
	case errors.Is(err, types.ErrPrivateKnowledgeBase):
		class = "private_denied"
	case errors.Is(err, gorm.ErrRecordNotFound):
		class = "not_found"
	case errors.As(err, &state):
		code := state.SQLState()
		valid := len(code) == 5
		for _, character := range code {
			if character < '0' || character > '9' {
				if character < 'A' || character > 'Z' {
					valid = false
				}
			}
		}
		if valid {
			class = "sqlstate_" + code
		}
	}
	observe(stage, class)
}
