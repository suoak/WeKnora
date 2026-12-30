package agent

import (
	"context"
	"fmt"

	"github.com/Tencent/WeKnora/internal/models/chat"
)

// finalInputCompletionBudget checks the model-context view used for sending.
// It never removes messages or retries with a smaller transcript.
func (e *AgentEngine) finalInputCompletionBudget(ctx context.Context, encoded []chat.Message) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if e.config == nil || e.config.MaxContextTokens <= 0 {
		return e.clampCompletionBudgetToContext(0), nil
	}
	window := e.config.MaxContextTokens
	input := e.tokenEstimator.EstimateMessages(encoded)
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	// Preserve every message, including empty assistant frames. The existing
	// clamp already handles positive space correctly; its one-token floor
	// cannot make a request fit when no generation space actually remains.
	available := window - contextSafetyTokens - input
	if available > 0 {
		return e.clampCompletionBudgetToContext(input), nil
	}
	// Source authorization is independent of the model-facing transcript.
	// Never shrink its scope, omit an uncited source, or trim necessary tool
	// text just to make this request pass. The caller keeps the failed turn.
	return 0, fmt.Errorf("final synthesis input cannot fit without losing necessary evidence: "+
		"estimated input=%d, available completion=%d, safety reserve=%d, window=%d; "+
		"narrow the question or explicitly select fewer documents, then retry",
		input, available, contextSafetyTokens, window)
}
