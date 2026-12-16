package repository

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// WithWikiServiceReadSnapshot invokes the explicit production operation
// adapter without widening the CRUD interface. Unknown test/legacy services
// receive no private SQLite proof owner or approval set. Their existing guards
// remain authoritative; this fallback grants nothing.
func WithWikiServiceReadSnapshot(ctx context.Context, service interfaces.WikiPageService,
	read func(context.Context, interfaces.WikiPageService) error,
) error {
	if scoped, ok := service.(interface {
		WithWikiInteractiveSnapshot(context.Context, func(context.Context, interfaces.WikiPageService) error) error
	}); ok {
		return scoped.WithWikiInteractiveSnapshot(ctx, read)
	}
	return read(ctx, service)
}
