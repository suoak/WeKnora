package agent

import (
	"context"
	"fmt"

	"github.com/Tencent/WeKnora/internal/models/chat"
)

// prepareFinalInput adapts the pre-request window check from upstream
// f319acf783589a2cad539874d18a2387eeca012a. The final prompt is already in
// messages, and the estimate uses the same model-context encoding as the send.
// Unlike the upstream overflow recovery, this path never calls a summarizer,
// retries a model, splits a turn, or replaces evidence with a lossy preview.
func (e *AgentEngine) prepareFinalInput(
	ctx context.Context, messages []chat.Message,
) ([]chat.Message, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if e.config == nil || e.config.MaxContextTokens <= 0 {
		return messages, e.clampCompletionBudgetToContext(0), nil
	}
	window := e.config.MaxContextTokens
	input := e.tokenEstimator.EstimateMessages(e.modelContext.EncodeMessages(messages))
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	// Preserve every message, including empty assistant frames. The existing
	// clamp already handles positive space correctly; its one-token floor
	// cannot make a request fit when no generation space actually remains.
	available := window - contextSafetyTokens - input
	if available > 0 {
		return messages, e.clampCompletionBudgetToContext(input), nil
	}
	// Source authorization is independent of the model-facing transcript.
	// Never shrink its scope, omit an uncited source, or trim necessary tool
	// text just to make this request pass. The caller keeps the failed turn.
	return nil, 0, fmt.Errorf("final synthesis input cannot fit without losing necessary evidence: "+
		"estimated input=%d, available completion=%d, safety reserve=%d, window=%d; "+
		"narrow the question or explicitly select fewer documents, then retry",
		input, available, contextSafetyTokens, window)
}
