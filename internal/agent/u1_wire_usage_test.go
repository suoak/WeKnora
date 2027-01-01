package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/api"
	"github.com/Tencent/WeKnora/internal/models/api/openaicompletions"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// The embedded real protocol client supplies Chat/ChatStream. The override
// observes the exact record bound by the production stream driver, not a
// separately fabricated record or counters.
type u1ObservedWire struct {
	*openaicompletions.Client
	calls chan *api.UsageCall
}

func TestU1ExecuteLoopCutsBeforeCompleteEvent(t *testing.T) {
	m := &mockChat{responses: []mockResponse{{chunks: []types.StreamResponse{{
		ResponseType: types.ResponseTypeAnswer, Content: "answer", Done: true, FinishReason: "stop",
		Usage: &types.TokenUsage{PromptTokens: 5, CompletionTokens: 2, TotalTokens: 7},
	}}}}}
	e := newTestEngine(t, m)
	var got *types.AgentUsageSettlement
	e.eventBus.On(event.EventAgentComplete, func(_ context.Context, evt event.Event) error {
		data := evt.Data.(event.AgentCompleteData)
		got = data.UsageSettlement
		return nil
	})
	ctx := context.WithValue(context.Background(), types.RequestIDContextKey, "r")
	state, err := e.executeLoop(ctx, &types.AgentState{}, "q", emptyMessages(), nil, "s", "m")
	require.NoError(t, err)
	require.NotNil(t, got, "the actual lifecycle defer must cut and attach authority before emitting completion")
	require.True(t, got.Matches("s", "m", "r"))
	require.Equal(t, 7, got.Usage.TotalTokens)
	require.Equal(t, 7, state.TurnUsage.TotalTokens)
	got.Usage.TotalTokens = 999
	require.Equal(t, 7, state.UsageSettlement.Usage.TotalTokens, "event snapshot is detached")
}
func (c *u1ObservedWire) GetModelName() string { return "u1-fixture" }
func (c *u1ObservedWire) GetModelID() string   { return "u1-fixture" }
func (c *u1ObservedWire) ChatStream(
	ctx context.Context, messages []chat.Message, opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	c.calls <- api.UsageCallFromContext(ctx)
	return c.Client.ChatStream(ctx, messages, opts)
}

func TestU1RealParserCancelAndTurnCutRetainFourRounds(t *testing.T) {
	t.Setenv("SSRF_WHITELIST", "127.0.0.1")
	rows := []types.TokenUsage{
		{PromptTokens: 24814, CompletionTokens: 284, TotalTokens: 25098, CacheReadTokens: 0},
		{PromptTokens: 34151, CompletionTokens: 225, TotalTokens: 34376, CacheReadTokens: 24576},
		{PromptTokens: 39489, CompletionTokens: 399, TotalTokens: 39888, CacheReadTokens: 34048},
		{PromptTokens: 48640, CompletionTokens: 181, TotalTokens: 48821, CacheReadTokens: 39424},
	}
	var requests atomic.Int32
	started := make(chan int, 5)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(requests.Add(1)) - 1
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
		fl.Flush()
		started <- i
		if i >= len(rows) {
			<-r.Context().Done()
			return
		}
		u := rows[i]
		wire, _ := json.Marshal(map[string]any{"choices": []any{}, "usage": map[string]any{
			"prompt_tokens": u.PromptTokens, "completion_tokens": u.CompletionTokens, "total_tokens": u.TotalTokens,
			"prompt_cache_hit_tokens":  u.CacheReadTokens,
			"prompt_cache_miss_tokens": u.PromptTokens - u.CacheReadTokens,
		}})
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = fmt.Fprintf(w, "data: %s\n\n", wire)
		fl.Flush()
		if i == 3 {
			<-r.Context().Done()
			return
		} // no [DONE] for Round4
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	t.Cleanup(server.Close)
	wire := &u1ObservedWire{Client: openaicompletions.New(openaicompletions.Config{
		Endpoint: api.Endpoint{BaseURL: server.URL, Model: "u1-fixture", Auth: api.NoAuth(), Client: server.Client()},
		Settings: api.DefaultOpenAICompletions(),
	}), calls: make(chan *api.UsageCall, 5)}
	e := newTestEngine(t, wire)
	ctx := context.WithValue(context.Background(), types.RequestIDContextKey, "r")
	state := &types.AgentState{}
	turn := &turnExecution{parent: ctx, state: state, usage: newExecutionUsage(ctx, "s", "m", state.TurnUsage)}
	ctx = context.WithValue(ctx, turnExecutionKey{}, turn)
	for i := 0; i < 5; i++ {
		callCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { _, err := e.streamLLMToEventBus(callCtx, emptyMessages(), nil, nil); done <- err }()
		c := <-wire.calls
		require.NotNil(t, c)
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatal("request did not start")
		}
		if i == 3 {
			// Observe the real adapter's publication, never infer parsing from
			// a server Flush or sleep. Consumer is the production driver.
			deadline := time.NewTimer(3 * time.Second)
			tick := time.NewTicker(time.Millisecond)
			waiting := true
			for waiting {
				s := c.Snapshot()
				if s.Known && s.Final && s.Usage.TotalTokens == 48821 {
					break
				}
				select {
				case <-tick.C:
				case <-deadline.C:
					cancel()
					tick.Stop()
					t.Fatal("Round4 usage was not parsed")
				}
			}
			tick.Stop()
			deadline.Stop()
		}
		if i >= 3 {
			cancel()
		}
		select {
		case err := <-done:
			if i < 3 {
				require.NoError(t, err)
			}
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatal("stream did not exit")
		}
		cancel()
	}
	turn.cutUsage() // same production cut used before lifecycle completion
	cut := state.UsageSettlement
	require.True(t, cut.Matches("s", "m", "r"))
	require.Equal(t, 147094, cut.Usage.PromptTokens)
	require.Equal(t, 1089, cut.Usage.CompletionTokens)
	require.Equal(t, 148183, cut.Usage.TotalTokens)
	require.Equal(t, 98048, cut.Usage.CacheReadTokens)
	require.True(t, cut.Partial, "fifth attempt has no provider usage; do not invent zero")
	require.Equal(t, 148183, state.TurnUsage.TotalTokens)
	turn.cutUsage()
	require.Equal(t, 148183, state.TurnUsage.TotalTokens, "duplicate settlement must not double count")
}

// Current 38b865 forced synthesis rebuilds its context from the authorized
// parent. This regression exercises the real driver and admission, not an
// independently fabricated usage sum. No deadline or cancellation changes.
func TestU1PortForcedSynthesisRetainsSameTurnBook(t *testing.T) {
	first := retrievalToolResponse("c1", "search_knowledge", `{"query":"q"}`)
	first.chunks[0].Usage = &types.TokenUsage{TotalTokens: 7}
	final := plainAnswerResponse("final answer")
	final.chunks[0].Usage = &types.TokenUsage{TotalTokens: 11}
	model := &mockChat{responses: []mockResponse{first, final}}
	engine, _ := retrievalEngineWithModels(t, model)
	engine.config.MaxIterations = 1
	ctx := context.WithValue(context.Background(), types.RequestIDContextKey, "port-r")
	complete := 0
	engine.eventBus.On(event.EventAgentComplete, func(_ context.Context, evt event.Event) error {
		complete++
		data := evt.Data.(event.AgentCompleteData)
		require.NotNil(t, data.UsageSettlement)
		require.Equal(t, 18, data.UsageSettlement.Usage.TotalTokens)
		return nil
	})
	state, err := engine.executeLoop(ctx, &types.AgentState{}, "q", emptyMessages(), nil, "s", "m")
	require.NoError(t, err)
	require.Equal(t, 1, complete)
	require.Equal(t, 2, model.callCount)
	require.Equal(t, 18, state.TurnUsage.TotalTokens)
	require.False(t, state.UsageSettlement.Partial)
}
