package agent

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type independentOriginalEarlyTerminalChat struct{ *mockChat }

func (m *independentOriginalEarlyTerminalChat) ChatStream(
	ctx context.Context,
	_ []chat.Message,
	_ *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	ch := make(chan types.StreamResponse)
	go func() {
		defer close(ch)
		for _, c := range []types.StreamResponse{
			{ResponseType: types.ResponseTypeThinking, Content: "reasoning", Done: false},
			{ResponseType: types.ResponseTypeThinking, Done: true},
			{ResponseType: types.ResponseTypeAnswer, Content: "unfinished answer", Done: false},
		} {
			select {
			case ch <- c:
			case <-ctx.Done():
				return
			}
		}
		<-ctx.Done()
	}()
	return ch, nil
}

func TestIndependentOriginalRevisionThinkingDoneThenCanceledAnswer(t *testing.T) {
	e := newTestEngine(t, &mockChat{})
	e.chatModel = &independentOriginalEarlyTerminalChat{&mockChat{}}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	s := &types.AgentState{}
	err := e.streamFinalAnswerWithPrompt(ctx, "synthetic", s, "review", emptyMessages(), "final")
	t.Logf("ctx=%v err=%v final=%q", ctx.Err(), err, s.FinalAnswer)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Empty(t, s.FinalAnswer)
}

func TestIndependentOriginalRevisionStructuredRepeatSixIncludesFirst(t *testing.T) {
	var p retrievalProgress
	now := time.Now()
	for i := 0; i < 6; i++ {
		p.observe([]types.ToolCall{lmtRetrievalCall("list_documents", "kb", "doc")}, now)
	}
	t.Logf("identical=%d cyclic=%d noEvidence=%d exhausted=%v", p.identical, p.cyclic, p.noEvidence, p.exhausted(now))
	require.True(t, p.exhausted(now), "upstream identical boundary includes the first successful batch")
}

func TestIndependentOriginalRevisionDistinctEmptyDocumentHeadersAreVisibleProgress(t *testing.T) {
	var p retrievalProgress
	now := time.Now()
	e := newTestEngine(t, &mockChat{})
	var last string
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("doc-%d", i)
		call := types.ToolCall{
			Name: "read_document",
			Args: map[string]any{"id": id},
			Result: &types.ToolResult{
				Success: true,
				Data: map[string]any{
					"display_type": "knowledge_chunks_list", "knowledge_id": id, "knowledge_title": id,
					"document": map[string]any{"knowledge_id": id, "title": id}, "chunks": []map[string]any{},
				},
			},
		}
		view := e.modelContext.ModelToolResultForTool(call.Name, call.Result)
		require.NotEqual(t, last, view)
		last = view
		p.observe([]types.ToolCall{call}, now)
	}
	t.Logf("seen=%d noEvidence=%d exhausted=%v", p.seenCount, p.noEvidence, p.exhausted(now))
	require.False(t, p.exhausted(now), "different rendered document headers are new evidence")
}
