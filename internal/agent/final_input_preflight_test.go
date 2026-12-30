package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/modelcontext"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type finalInputProbe struct {
	*mockChat
	deadline time.Time
	onCall   func()
}

func (m *finalInputProbe) ChatStream(ctx context.Context, messages []chat.Message,
	opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	m.deadline, _ = ctx.Deadline()
	if m.onCall != nil {
		m.onCall()
	}
	return m.mockChat.ChatStream(ctx, messages, opts)
}

func finalInputFixture(t *testing.T) (*AgentEngine, *finalInputProbe) {
	t.Helper()
	model := &finalInputProbe{mockChat: &mockChat{responses: []mockResponse{{chunks: []types.StreamResponse{
		{ResponseType: types.ResponseTypeAnswer, Content: strings.Repeat("verified final evidence ", 8)},
		{ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: "stop"},
	}}}}}
	e := newTestEngine(t, model)
	e.config.MaxCompletionTokens = 64
	return e, model
}

func finalInputConversation(body string) []chat.Message {
	return []chat.Message{
		{Role: "system", Content: "Use all selected libraries and disclose incomplete coverage."},
		{Role: "user", Content: "Compare both documents; keep every source restriction."},
		{Role: "assistant", ToolCalls: []chat.ToolCall{
			{ID: "pair-a", Type: "function", Function: chat.FunctionCall{Name: "fixture_read", Arguments: "{}"}},
			{ID: "pair-b", Type: "function", Function: chat.FunctionCall{Name: "fixture_read", Arguments: "{}"}},
		}},
		{Role: "tool", Name: "fixture_read", ToolCallID: "pair-a", Content: body},
		{Role: "tool", Name: "fixture_read", ToolCallID: "pair-b", Content: "uncited library B; version=2"},
		{Role: "user", Content: "<steer_message>Use both libraries; preserve the comparison.</steer_message>"},
	}
}

func finalInputWithEmptyFrames(messages []chat.Message) []chat.Message {
	out := append([]chat.Message(nil), messages[:2]...)
	for range 1000 {
		out = append(out, chat.Message{Role: "assistant"})
	}
	return append(out, messages[2:]...)
}

func finalInputExpected(e *AgentEngine, messages []chat.Message) []chat.Message {
	input := append([]chat.Message(nil), messages...)
	input = append(input, chat.Message{Role: "user", Content: defaultFinalAnswerPrompt})
	return e.modelContext.EncodeMessages(input)
}

func finalInputFitWindow(e *AgentEngine, messages []chat.Message) int {
	return e.tokenEstimator.EstimateMessages(finalInputExpected(e, messages)) +
		e.getCompletionTokenBudget() + contextSafetyTokens
}

func finalInputLog(t *testing.T, e *AgentEngine, before []chat.Message, model *finalInputProbe) {
	t.Helper()
	encoded := finalInputExpected(e, before)
	data, err := json.Marshal(encoded)
	require.NoError(t, err)
	beforeTokens := e.tokenEstimator.EstimateMessages(encoded)
	afterTokens, afterBytes, afterMessages := -1, -1, -1
	if len(model.calls) > 0 {
		sent := model.calls[len(model.calls)-1]
		afterTokens = e.tokenEstimator.EstimateMessages(sent)
		dataAfter, err := json.Marshal(sent)
		require.NoError(t, err)
		afterBytes, afterMessages = len(dataAfter), len(sent)
	}
	t.Logf("before messages=%d bytes=%d tokens=%d; sent=%t "+
		"after messages=%d bytes=%d tokens=%d window=%d completion=%d",
		len(encoded), len(data), beforeTokens, len(model.calls) > 0, afterMessages, afterBytes, afterTokens,
		e.config.MaxContextTokens, e.getCompletionTokenBudget())
}

// The upstream oversized-history and last-large-tool-result cases cannot be
// repaired losslessly here. Reject before any model/summary/tool invocation.
func TestFinalInputPreflightRejectsNecessaryOversizedInput(t *testing.T) {
	for _, kind := range []string{"history", "last_tool_result"} {
		t.Run(kind, func(t *testing.T) {
			e, model := finalInputFixture(t)
			small := finalInputConversation("library A; version=1")
			e.config.MaxContextTokens = finalInputFitWindow(e, small)
			messages := append([]chat.Message(nil), small...)
			if kind == "history" {
				messages = append(messages[:1:1], append([]chat.Message{{
					Role: "assistant", Content: strings.Repeat("necessary historical constraint ", 3000),
				}}, messages[1:]...)...)
			} else {
				messages[4].Content = strings.Repeat("uncited library B necessary evidence version=2 ", 3000)
			}
			original := append([]chat.Message(nil), messages...)
			state := &types.AgentState{RoundSteps: []types.AgentStep{{Thought: "retained evidence"}}}
			done := 0
			e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
				if evt.Data.(event.AgentFinalAnswerData).Done {
					done++
				}
				return nil
			})
			err := e.streamFinalAnswerToEventBus(t.Context(), "compare", state, "s", messages)
			finalInputLog(t, e, messages, model)
			require.ErrorContains(t, err, "narrow")
			require.Zero(t, model.callCount, "no summarizer, retry or final model request may be sent")
			require.False(t, state.IsComplete)
			require.Empty(t, state.FinalAnswer)
			require.Empty(t, state.KnowledgeRefs)
			require.Zero(t, done)
			require.Equal(t, original, messages)
			require.Equal(t, "retained evidence", state.RoundSteps[0].Thought)
		})
	}
}

func TestFinalInputPreflightEmptyFramesAndBoundary(t *testing.T) {
	for _, kind := range []string{
		"normal", "normal_with_empty_frames", "at_boundary", "one_token_short", "empty_frames",
	} {
		t.Run(kind, func(t *testing.T) {
			e, model := finalInputFixture(t)
			clean := finalInputConversation("library A evidence; version=1")
			messages := clean
			e.config.MaxContextTokens = finalInputFitWindow(e, clean)
			if kind == "normal" {
				e.config.MaxContextTokens += 1000
			}
			if kind == "one_token_short" {
				e.config.MaxContextTokens--
			}
			if kind == "empty_frames" {
				messages = finalInputWithEmptyFrames(clean)
			}
			if kind == "normal_with_empty_frames" {
				messages = finalInputWithEmptyFrames(clean)
				e.config.MaxContextTokens = finalInputFitWindow(e, messages) + 1000
			}
			original := append([]chat.Message(nil), messages...)
			state := &types.AgentState{}
			err := e.streamFinalAnswerToEventBus(t.Context(), "compare", state, "s", messages)
			finalInputLog(t, e, messages, model)
			if kind == "one_token_short" {
				require.ErrorContains(t, err, "narrow")
				require.Zero(t, model.callCount)
				require.False(t, state.IsComplete)
				return
			}
			require.NoError(t, err)
			require.Equal(t, 1, model.callCount)
			want := clean
			if kind == "normal_with_empty_frames" {
				want = messages
			}
			require.Equal(t, finalInputExpected(e, want), model.calls[0])
			require.Equal(t, e.getCompletionTokenBudget(), model.opts[0].MaxCompletionTokens)
			require.Empty(t, model.opts[0].Tools)
			require.Equal(t, "none", model.opts[0].ToolChoice)
			require.Equal(t, original, messages, "the live tool results and pairing are never rewritten")
		})
	}
}

func TestFinalInputPreflightIncludesFinalPrompt(t *testing.T) {
	e, model := finalInputFixture(t)
	messages := finalInputConversation("all necessary evidence")
	e.config.MaxContextTokens = finalInputFitWindow(e, messages)
	state := &types.AgentState{}
	err := e.streamFinalAnswerWithPrompt(t.Context(), "compare", state, "s", messages,
		strings.Repeat("required final source restriction ", 3000))
	require.ErrorContains(t, err, "narrow")
	require.Zero(t, model.callCount)
	require.False(t, state.IsComplete)
}

func TestFinalInputPreflightCountsEncodedInput(t *testing.T) {
	e, model := finalInputFixture(t)
	const citation = `<kb doc="Synthetic" chunk_id="very-long-opaque-chunk-identity" kb_id="library-a" />`
	e.modelContext.RegisterChunk(modelcontext.ChunkReference{
		ChunkID: "very-long-opaque-chunk-identity", KnowledgeBaseID: "library-a", DocumentTitle: "Synthetic",
	})
	messages := finalInputConversation("necessary tool body")
	messages = append(messages, chat.Message{Role: "assistant", Content: strings.Repeat(citation, 100)})
	encoded := finalInputExpected(e, messages)
	raw := append(append([]chat.Message(nil), messages...),
		chat.Message{Role: "user", Content: defaultFinalAnswerPrompt})
	require.Greater(t, e.tokenEstimator.EstimateMessages(raw), e.tokenEstimator.EstimateMessages(encoded))
	e.config.MaxContextTokens = finalInputFitWindow(e, messages)
	err := e.streamFinalAnswerToEventBus(t.Context(), "compare", &types.AgentState{}, "s", messages)
	finalInputLog(t, e, messages, model)
	require.NoError(t, err)
	require.Equal(t, 1, model.callCount)
	require.Equal(t, encoded, model.calls[0])
	require.Equal(t, e.getCompletionTokenBudget(), model.opts[0].MaxCompletionTokens)
}

func TestFinalInputPreflightDoesNotRemoveOpaqueOrMarkedMessages(t *testing.T) {
	for _, message := range []chat.Message{
		{Role: "assistant", ReasoningContent: "provider-required reasoning"},
		{Role: "assistant", ReasoningSignature: "opaque-provider-signature"},
		{Role: "assistant", Images: []string{"https://example.invalid/necessary-image"}},
		{Role: "assistant", Kind: chat.MessageKindCompactionSummary},
		{Role: "assistant", TurnID: "stored-turn-boundary"},
	} {
		e, model := finalInputFixture(t)
		clean := finalInputConversation("complete evidence")
		messages := finalInputWithEmptyFrames(append(clean, message))
		e.config.MaxContextTokens = finalInputFitWindow(e, clean)
		err := e.streamFinalAnswerToEventBus(t.Context(), "compare", &types.AgentState{}, "s", messages)
		finalInputLog(t, e, messages, model)
		require.Error(t, err, "opaque data and stored turn markers are never empty-frame candidates")
		require.Zero(t, model.callCount)
	}
}

func TestFinalInputPreflightKeepsCancellationAndBudgetCaps(t *testing.T) {
	for _, kind := range []string{"synthesis", "overall", "parent", "canceled", "overflow_no_retry"} {
		t.Run(kind, func(t *testing.T) {
			e, model := finalInputFixture(t)
			now := time.Now()
			e.now = func() time.Time { return now }
			messages := finalInputConversation("complete evidence")
			e.config.MaxContextTokens = finalInputFitWindow(e, messages)
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			p := &retrievalProgress{started: now.Add(-160 * time.Second)}
			wantDeadline := now.Add(retrievalSynthesisBudget)
			if kind == "overall" {
				p.started = now.Add(-220 * time.Second)
				wantDeadline = p.started.Add(retrievalOverallBudget)
			}
			if kind == "parent" {
				var stop context.CancelFunc
				wantDeadline = now.Add(10 * time.Second)
				parent, stop = context.WithDeadline(parent, wantDeadline)
				defer stop()
				p.parentDeadline = wantDeadline
			}
			if kind == "canceled" {
				cancel()
			}
			if kind == "overflow_no_retry" {
				model.responses = []mockResponse{{chunks: []types.StreamResponse{{
					ResponseType: types.ResponseTypeError, Content: "context_length_exceeded", Done: true,
				}}}}
			}
			state := &types.AgentState{}
			turn := &turnExecution{parent: parent, state: state, retrieval: p}
			ctx := context.WithValue(parent, turnExecutionKey{}, turn)
			err := e.streamFinalAnswerToEventBus(ctx, "compare", state, "s", messages)
			if kind == "canceled" {
				require.ErrorIs(t, err, context.Canceled)
				require.Zero(t, model.callCount)
				return
			}
			require.Equal(t, 1, model.callCount)
			require.Equal(t, wantDeadline, model.deadline)
			if kind == "overflow_no_retry" {
				require.Error(t, err)
				require.False(t, state.IsComplete)
				require.Empty(t, state.FinalAnswer)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestFinalInputPreflightPreservesFullAuthorizationClosure(t *testing.T) {
	for _, kind := range []string{
		"authorized", "revoke_uncited_library", "uncited_version", "mixed_denial", "coverage",
	} {
		t.Run(kind, func(t *testing.T) {
			ctx, scope, _, members, _, docs, _, _ := answerRefsScopedFixture(t)
			before, err := scope.EvidenceSnapshot(ctx)
			require.NoError(t, err)
			require.Len(t, before, 2)
			e, model := finalInputFixture(t)
			clean := finalInputConversation("authorized library A evidence")
			messages := finalInputWithEmptyFrames(clean)
			e.config.MaxContextTokens = finalInputFitWindow(e, clean)
			model.onCall = func() {
				switch kind {
				case "revoke_uncited_library", "mixed_denial":
					delete(members, 2)
				case "uncited_version":
					docs[1].UpdatedAt = docs[1].UpdatedAt.Add(time.Second)
				case "coverage":
					scope.RecordCoverageFailure()
				}
			}
			done, refs := 0, 0
			e.eventBus.On(event.EventAgentFinalAnswer, func(work context.Context, evt event.Event) error {
				if err := scope.ValidateOutput(work); err != nil {
					if kind == "mixed_denial" {
						return errors.Join(err, context.DeadlineExceeded)
					}
					return err
				}
				if evt.Data.(event.AgentFinalAnswerData).Done {
					done++
				}
				return nil
			})
			e.eventBus.On(event.EventAgentReferences, func(context.Context, event.Event) error { refs++; return nil })
			state := &types.AgentState{}
			err = e.streamFinalAnswerToEventBus(ctx, "compare", state, "s", messages)
			finalInputLog(t, e, messages, model)
			require.Equal(t, 1, model.callCount)
			require.Equal(t, finalInputExpected(e, clean), model.calls[0])
			if kind == "authorized" {
				require.NoError(t, err)
				after, err := scope.EvidenceSnapshot(ctx)
				require.NoError(t, err)
				require.Equal(t, before, after, "both libraries and uncited versions remain in the live closure")
				require.Equal(t, 1, done)
			} else {
				require.Error(t, err)
				if kind != "coverage" {
					require.ErrorIs(t, err, access.ErrForbidden)
				}
				require.False(t, state.IsComplete)
				require.Empty(t, state.FinalAnswer)
				require.Empty(t, state.KnowledgeRefs)
				require.Zero(t, done)
				require.Zero(t, refs)
			}
		})
	}
}
