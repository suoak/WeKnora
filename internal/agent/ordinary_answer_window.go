package agent

import (
	"context"

	"github.com/Tencent/WeKnora/internal/answerwindow"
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
	peek := func(context.Context) (bool, error) { return false, nil }
	if e.steerSink != nil {
		sink, ok := e.steerSink.(strictPendingSteer)
		if !ok {
			return ctx, nil // Legacy sinks retain their exact original phase path.
		}
		peek = func(work context.Context) (bool, error) { return sink.HasPendingSteer(work, session, message) }
	}
	eligible := p.completeSearchEvidence && p.accessDenied == nil && !p.exhausted(e.currentTime())
	if !eligible {
		return ctx, nil
	}
	return answerwindow.New(parent, ctx, p.retrievalDeadline(), p.overallDeadline(),
		p.budgets.resolved().synthesis, eligible, peek)
}
