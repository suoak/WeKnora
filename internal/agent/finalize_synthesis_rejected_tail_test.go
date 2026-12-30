package agent

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestFinalSynthesisRejectedTerminalDoesNotPublishTail(t *testing.T) {
	const (
		forbiddenTail = "forbidden-tail!"
		providerError = "synthetic provider rejection"
		decoderTail   = "re"
	)
	failed := types.StreamResponse{
		ResponseType: types.ResponseTypeError, Done: true, Content: providerError,
		Usage: &types.TokenUsage{TotalTokens: 5},
	}
	for _, tc := range []struct {
		name     string
		rejected []types.StreamResponse
		wantErr  string
		eofTail  bool
	}{
		{
			name: "incomplete_done_then_usage",
			rejected: []types.StreamResponse{{
				ResponseType: types.ResponseTypeAnswer, Content: forbiddenTail, Done: true,
				FinishReason: types.FinishReasonIncomplete, Usage: &types.TokenUsage{TotalTokens: 5},
			}},
			wantErr: types.StreamEndedEarlyError,
		},
		{
			name: "error_then_done_and_usage",
			rejected: []types.StreamResponse{
				failed,
				{
					ResponseType: types.ResponseTypeAnswer, Content: forbiddenTail, Done: true,
					FinishReason: "stop", Usage: &types.TokenUsage{TotalTokens: 11},
				},
			},
			wantErr: providerError,
		},
		{
			name: "error_then_decoder_tail_at_eof",
			rejected: []types.StreamResponse{
				failed,
				{ResponseType: types.ResponseTypeAnswer, Content: decoderTail},
			},
			wantErr: providerError,
			eofTail: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				chunks := []types.StreamResponse{{
					ResponseType: types.ResponseTypeAnswer, Content: "first",
					Usage: &types.TokenUsage{TotalTokens: 3},
				}}
				chunks = append(chunks, tc.rejected...)
				chunks = append(chunks, types.StreamResponse{
					ResponseType: types.ResponseTypeAnswer,
					Usage:        &types.TokenUsage{TotalTokens: 17},
				})
				model := &mockChat{responses: []mockResponse{{chunks: chunks}}}
				engine := newTestEngine(t, model)
				if tc.eofTail {
					// This ordinary suffix is held as a possible resource
					// prefix and only released when the decoder sees EOF.
					decoder := engine.modelContext.StreamDecoder()
					require.Empty(t, decoder.Feed(decoderTail))
					require.Empty(t, decoder.Feed(""))
					require.Equal(t, decoderTail, decoder.Flush())
				}
				recorder := &synthesisAnswerRecorder{}
				recorder.attach(engine)
				referenceEvents := 0
				engine.eventBus.On(event.EventAgentReferences, func(context.Context, event.Event) error {
					referenceEvents++
					return nil
				})
				parent := context.Background()
				state := &types.AgentState{TurnUsage: types.TokenUsage{TotalTokens: 7}}
				ctx := context.WithValue(parent, turnExecutionKey{}, &turnExecution{parent: parent, state: state})
				err := engine.streamFinalAnswerToEventBus(ctx, "synthetic query", state, "session", emptyMessages())
				require.EqualError(t, err, "LLM stream error: "+tc.wantErr)
				require.Equal(t, 1, model.callCount)
				require.Equal(t, 24, state.TurnUsage.TotalTokens, "add the final usage snapshot once")
				require.False(t, state.IsComplete)
				require.Empty(t, state.FinalAnswer)
				require.Empty(t, state.KnowledgeRefs)
				require.Zero(t, referenceEvents)
				body, _, _, frames := recorder.snapshot()
				require.Zero(t, synthesisAnswerDoneCount(frames))
				require.Equal(t, "first", body, "rejected synthesis must leave only the pre-failure publication")
			})
		})
	}
}
