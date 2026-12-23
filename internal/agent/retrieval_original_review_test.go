package agent

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// Model the actual guarded-chat cancellation contract: it closes its output
// channel on ctx.Done without inventing a provider error chunk.
type reviewClosingChat struct{ *mockChat }

func (m *reviewClosingChat) ChatStream(
	ctx context.Context,
	_ []chat.Message,
	_ *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	ch := make(chan types.StreamResponse)
	go func() {
		defer close(ch)
		select {
		case ch <- types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: "unvalidated partial"}:
		case <-ctx.Done():
			return
		}
		<-ctx.Done()
	}()
	return ch, nil
}

func TestReviewSynthesisDeadlineMustNotCompletePartial(t *testing.T) {
	engine := newTestEngine(t, &mockChat{})
	engine.chatModel = &reviewClosingChat{&mockChat{}}
	var done int
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		if evt.Data.(event.AgentFinalAnswerData).Done {
			done++
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	state := &types.AgentState{}
	err := engine.streamFinalAnswerWithPrompt(ctx, "synthetic", state, "review", emptyMessages(), "final")
	t.Logf("ctx=%v err=%v final=%q done=%d", ctx.Err(), err, state.FinalAnswer, done)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Empty(t, state.FinalAnswer)
	require.Zero(t, done)
}

func TestReviewInvisibleDirectoryFieldsMustNotResetProgress(t *testing.T) {
	engine := newTestEngine(t, &mockChat{})
	var p retrievalProgress
	now := time.Now()
	var visible string
	for i := 0; i < 10; i++ {
		call := lmtRetrievalCall("list_documents", "kb", "doc")
		row := call.Result.Data["documents"].([]map[string]any)[0]
		// Directory renderer exposes YYYY-MM-DD only and omits file_size.
		row["updated_at"] = fmt.Sprintf("2026-12-21T12:00:%02dZ", i)
		row["file_size"] = 100 + i
		rendered := engine.modelContext.ModelToolResultForTool(call.Name, call.Result)
		if i == 0 {
			visible = rendered
		} else {
			require.Equal(t, visible, rendered)
		}
		p.observe([]types.ToolCall{call}, now)
	}
	t.Logf("calls=%d noEvidence=%d identical=%d exhausted=%v", p.calls, p.noEvidence, p.identical, p.exhausted(now))
	require.True(t, p.exhausted(now), "identical model-visible evidence must reach a no-progress boundary")
}

func TestReviewNewKBNamespaceMustResetLoopStreak(t *testing.T) {
	var p retrievalProgress
	now := time.Now()
	for i := 0; i < 6; i++ {
		call := lmtChunkCall("search_knowledge", fmt.Sprintf("kb-%d", i), "same-local-doc", "same-local-chunk")
		call.Args = map[string]any{"query": "same query"}
		row := call.Result.Data["results"].([]map[string]any)[0]
		row["knowledge_base_id"] = fmt.Sprintf("kb-%d", i)
		p.observe([]types.ToolCall{call}, now)
	}
	t.Logf("seen=%d identical=%d cyclic=%d noEvidence=%d reason=%s",
		p.seenCount,
		p.identical,
		p.cyclic,
		p.noEvidence,
		p.stopReasonAt(now))
	require.Equal(t, 6, p.seenCount, "every authorized KB namespace supplied new evidence")
	require.False(t, p.exhausted(now), "new namespaced evidence must clear the no-progress streak")
}
