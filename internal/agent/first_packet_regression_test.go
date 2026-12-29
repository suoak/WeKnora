package agent

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type blockingStartChat struct{ *mockChat }

func (m *blockingStartChat) ChatStream(
	ctx context.Context, _ []chat.Message, _ *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestEvidenceTimeoutGoesDirectlyToSingleToolFreeSynthesis(t *testing.T) {
	first := retrievalToolResponse("call-0", "search_knowledge", `{"query":"q0"}`)
	for i := 1; i < 8; i++ {
		first.chunks[0].ToolCalls = append(first.chunks[0].ToolCalls, types.LLMToolCall{
			ID: fmt.Sprintf("call-%d", i), Type: "function",
			Function: types.FunctionCall{Name: "search_knowledge", Arguments: fmt.Sprintf(`{"query":"q%d"}`, i)},
		})
	}
	model := &mockChat{responses: []mockResponse{
		first,
		{chunks: []types.StreamResponse{{ResponseType: types.ResponseTypeError, Content: "upstream timeout"}}},
		plainAnswerResponse("answer with obtained evidence"),
	}}
	e := newRetrievalTestEngine(t, model, newVirtualClock())
	tool := newResultSequenceTool("search_knowledge", func(i int) map[string]any {
		return map[string]any{"results": []map[string]any{{
			"chunk_id": fmt.Sprintf("c%d", i), "knowledge_id": "d", "content": "verified evidence",
		}}}
	})
	e.toolRegistry.RegisterTool(tool)
	state, err := e.executeLoop(context.Background(), &types.AgentState{}, "q", emptyMessages(), nil, "s", "m")
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	require.Equal(t, 8, tool.count())
	require.Equal(t, 3, model.callCount, "no retry of the timed-out tool-enabled round")
	require.Empty(t, model.opts[2].Tools)
	require.Equal(t, "none", model.opts[2].ToolChoice)
}

func TestFirstModelBadRequestDoesNotRetry(t *testing.T) {
	model := &mockChat{responses: []mockResponse{{chunks: []types.StreamResponse{{
		ResponseType: types.ResponseTypeError, Content: "HTTP 400 Bad Request",
	}}}}}
	e := newTestEngine(t, model)
	_, err := e.executeLoop(context.Background(), &types.AgentState{}, "q", emptyMessages(), nil, "s", "m")
	require.ErrorContains(t, err, "400")
	require.Equal(t, 1, model.callCount)
}

func TestFirstPacketBlockedStartHonorsWatchdogAndParent(t *testing.T) {
	t.Logf("child GOTMPDIR=%s TEMP=%s TMP=%s os.TempDir=%s",
		os.Getenv("GOTMPDIR"), os.Getenv("TEMP"), os.Getenv("TMP"), os.TempDir())
	for _, parentCancel := range []bool{false, true} {
		t.Run(map[bool]string{false: "stall", true: "parent"}[parentCancel], func(t *testing.T) {
			e := newTestEngine(t, &blockingStartChat{&mockChat{}})
			e.config.LLMCallTimeout = 1
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if parentCancel {
				time.AfterFunc(20*time.Millisecond, cancel)
			}
			start := time.Now()
			_, err := e.streamLLMToEventBus(ctx, emptyMessages(), nil, nil)
			if parentCancel {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.ErrorContains(t, err, "stalled")
				require.NoError(t, ctx.Err())
			}
			require.Less(t, time.Since(start), 2*time.Second)
		})
	}
}
