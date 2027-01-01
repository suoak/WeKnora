package agent

import (
	"context"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
)

type strictPendingSteer interface {
	HasPendingSteer(context.Context, string, string) (bool, error)
}

// ordinaryAnswerContext gives an already admitted ordinary provider stream a
// fixed hard lifetime and independently cancelable retrieval boundary. The
// original context is retained unchanged for retrieval/tools. This adapts the
// active-stream watchdog and llmCtx cancellation used upstream (4c0d42c4,
// 0466c294, ccc510c9), while retaining our full live proof and turn budgets.
func (e *AgentEngine) ordinaryAnswerContext(ctx, parent context.Context, p *retrievalProgress,
	session, message string,
) (context.Context, *answerwindow.Window) {
	turn := executionFromContext(ctx)
	if !p.active() || turn == nil || turn.synthesis != synthesisIdle ||
		p.reserveDecisionDone || !p.overallDeadline().After(p.retrievalDeadline()) {
		return ctx, nil
	}
	// Only runs wired for strict steering use the window. Other runs keep
	// the original retrieval deadline for publication and bounded synthesis.
	sink, ok := e.steerSink.(strictPendingSteer)
	if !ok {
		return ctx, nil
	}
	eligible := p.completeSearchEvidence
	if !eligible {
		// A mixed or paged read cannot acquire complete-search credit. That
		// credit is needed to stop retrieval and open a different generation,
		// not to let this already admitted provider stream finish a scoped
		// answer from returned passages. Keep the new path Web-scoped and
		// provisional: only live-authorized body writes can reserve its time.
		// Inspect only workflow metadata here, not another namespace query.
		// The existing guard and publication path revalidate this scope live.
		scope, _ := ctx.Value(types.WebKnowledgeAccessContextKey).(*access.WebKnowledgeReadScope)
		eligible = scope != nil && ordinaryStreamEvidence(turn.state)
	}
	eligible = eligible && p.accessDenied == nil && !p.exhausted(e.currentTime())
	if !eligible {
		return ctx, nil
	}
	peek := func(work context.Context) (bool, error) { return sink.HasPendingSteer(work, session, message) }
	return answerwindow.New(parent, ctx, p.retrievalDeadline(), p.overallDeadline(),
		p.budgets.resolved().synthesis, eligible, peek)
}
