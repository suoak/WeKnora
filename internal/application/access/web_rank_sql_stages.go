package access

import "context"

type webRankSQLStagesKey struct{}

// WithWebRankSQLStages installs a server-owned diagnostic bridge. It carries
// no grant and is never enabled by a request field, credential or HTTP header.
func WithWebRankSQLStages(ctx context.Context,
	start func(context.Context, string) (context.Context, func()),
) context.Context {
	if start == nil {
		return ctx
	}
	return context.WithValue(ctx, webRankSQLStagesKey{}, start)
}

// BeginWebRankSQLStage accepts only fixed SQL phase labels. Every execution
// keeps the original caller, deadline and authorization context.
func BeginWebRankSQLStage(ctx context.Context, phase string) (context.Context, func()) {
	noop := func() {}
	switch phase {
	case "rank_indexed", "rank_dimension", "rank_keyword", "rank_vector":
	default:
		return ctx, noop
	}
	if ctx == nil {
		return ctx, noop
	}
	start, _ := ctx.Value(webRankSQLStagesKey{}).(func(context.Context, string) (context.Context, func()))
	if start == nil {
		return ctx, noop
	}
	next, finish := start(ctx, phase)
	if next == nil || finish == nil {
		return ctx, noop
	}
	return next, finish
}
