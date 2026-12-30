package agent

import (
	"context"
	"fmt"
	"reflect"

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
	completion := e.getCompletionTokenBudget()
	if e.config == nil || e.config.MaxContextTokens <= 0 {
		return messages, completion, nil
	}
	window := e.config.MaxContextTokens
	limit := window - completion - contextSafetyTokens
	input := e.tokenEstimator.EstimateMessages(e.modelContext.EncodeMessages(messages))
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if input <= limit {
		return messages, completion, nil
	}

	// Reuse only the empty-assistant removal rule of message sanitization,
	// with a stricter all-fields check. Do not run its role-merging or orphan
	// repair paths. Tool results, reasoning/signatures, images, stored turn
	// markers, summaries and every nonempty message remain byte-for-byte intact.
	// Apply this reduction only when necessary; normal inputs stay unchanged.
	bareAssistant := chat.Message{Role: "assistant"}
	reduced := make([]chat.Message, 0, len(messages))
	for _, message := range messages {
		if !reflect.DeepEqual(message, bareAssistant) {
			reduced = append(reduced, message)
		}
	}
	if len(reduced) != len(messages) {
		input = e.tokenEstimator.EstimateMessages(e.modelContext.EncodeMessages(reduced))
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		if input <= limit {
			return reduced, completion, nil
		}
	}
	// Source authorization is independent of the model-facing transcript.
	// Never shrink its scope, omit an uncited source, or trim necessary tool
	// text just to make this request pass. The caller keeps the failed turn.
	return nil, 0, fmt.Errorf("final synthesis input cannot fit without losing necessary evidence: "+
		"estimated input=%d, completion=%d, safety reserve=%d, window=%d; "+
		"narrow the question or explicitly select fewer documents, then retry",
		input, completion, contextSafetyTokens, window)
}
