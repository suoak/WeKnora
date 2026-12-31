package agent

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

type ordinaryBoundaryFrame struct {
	at    time.Duration
	frame types.StreamResponse
}

type ordinaryBoundaryChat struct {
	started  time.Time
	frames   []ordinaryBoundaryFrame
	finished chan struct{}
	closedAt time.Time
	calls    int
}

func (*ordinaryBoundaryChat) GetModelName() string { return "ordinary-boundary-fixture" }
func (*ordinaryBoundaryChat) GetModelID() string   { return "ordinary-boundary-fixture" }
func (*ordinaryBoundaryChat) Chat(context.Context, []chat.Message, *chat.ChatOptions) (*types.ChatResponse, error) {
	panic("unexpected non-stream request")
}

func (m *ordinaryBoundaryChat) ChatStream(ctx context.Context, _ []chat.Message,
	_ *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	m.calls++
	out := make(chan types.StreamResponse)
	go func() {
		defer close(out)
		defer close(m.finished)
		defer func() { m.closedAt = time.Now() }()
		for _, row := range m.frames {
			select {
			case <-time.After(time.Until(m.started.Add(row.at))):
			case <-ctx.Done():
				return
			}
			select {
			case out <- row.frame:
			case <-ctx.Done():
				return
			}
		}
		<-ctx.Done()
	}()
	return out, nil
}

func TestOrdinaryMixedChunkCandidatePrecedesAssociatedThoughtWrites(t *testing.T) {
	for _, mode := range []string{"thought_frame", "thought_done", "slow_first"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root := t.Context()
				start := time.Now()
				model := &ordinaryBoundaryChat{started: start, finished: make(chan struct{})}
				mixed := types.StreamResponse{
					ResponseType: types.ResponseTypeAnswer, Content: "<think>associated thought</think>known body",
				}
				model.frames = []ordinaryBoundaryFrame{
					{150 * time.Second, types.StreamResponse{
						ResponseType: types.ResponseTypeAnswer, Content: "first body",
					}},
					{170 * time.Second, mixed},
				}
				limit := 230 * time.Second
				if mode == "slow_first" {
					model.frames = []ordinaryBoundaryFrame{{150 * time.Second, mixed}}
					limit = 210 * time.Second
				}
				e := newTestEngine(t, model)
				e.config.LLMCallTimeout = 300 // Only the fixture's silent first 150s; production remains unchanged.
				phase, window := answerwindow.New(root, root, start.Add(180*time.Second),
					start.Add(240*time.Second), 60*time.Second, true,
					func(context.Context) (bool, error) { return false, nil })
				defer window.Close()
				phase = event.CapturePublications(phase)
				blocked := 0
				var published []time.Duration
				e.eventBus.On(event.EventAgentThought, func(ctx context.Context, evt event.Event) error {
					data := evt.Data.(event.AgentThoughtData)
					if data.Content != "" && mode != "thought_done" || data.Done && mode == "thought_done" {
						blocked++
						time.Sleep(5 * time.Second)
					}
					return ctx.Err()
				})
				e.eventBus.On(event.EventAgentFinalAnswer, func(ctx context.Context, evt event.Event) error {
					data := evt.Data.(event.AgentFinalAnswerData)
					require.False(t, data.Done)
					frame, stop := event.PublicationContext(ctx, root)
					defer stop()
					return event.CommitPublication(frame, func() error {
						published = append(published, time.Since(start))
						return nil
					})
				})
				_, err := e.streamThinkingToEventBus(phase, emptyMessages(), nil, 0, "s")
				<-model.finished
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Equal(t, 1, blocked, "the associated thought write must actually block")
				require.Equal(t, 1, model.calls)
				if mode == "slow_first" {
					require.Equal(t, []time.Duration{155 * time.Second}, published)
				} else {
					require.Equal(t, []time.Duration{150 * time.Second, 175 * time.Second}, published)
				}
				require.Equal(t, start.Add(limit), model.closedAt,
					"known body time precedes related thought/proof writes; acknowledgement must not renew it")
			})
		})
	}
}

func TestOrdinaryBlockedSummaryCannotChangeFollowingRound(t *testing.T) {
	logs := &ordinaryTimingLog{}
	app := logger.GetLogger(context.Background()).Logger
	oldHooks, oldLevel := app.Hooks, app.GetLevel()
	hooks := make(logrus.LevelHooks)
	for level, list := range oldHooks {
		hooks[level] = append([]logrus.Hook(nil), list...)
	}
	app.ReplaceHooks(hooks)
	app.AddHook(logs)
	app.SetLevel(logrus.InfoLevel)
	t.Cleanup(func() { app.ReplaceHooks(oldHooks); app.SetLevel(oldLevel) })
	synctest.Test(t, func(t *testing.T) {
		root, scope, _, _, _, _, _, _ := answerRefsScopedFixture(t)
		root, cancel := context.WithCancel(root)
		started := time.Now().Add(69 * time.Second)
		model := &ordinaryFollowingChat{inner: ordinaryWindowChat{
			mode: "before_tool", started: started, firstPublished: make(chan struct{}), finished: make(chan struct{}),
		}}
		e, _ := retrievalEngineWithModels(t, model)
		e.now = time.Now
		e.retrievalBudgets = retrievalBudgets{
			retrieve: 180 * time.Second, synthesis: 60 * time.Second, overall: 240 * time.Second,
		}
		e.toolRegistry = agenttools.NewToolRegistry()
		search := newResultSequenceTool("search_knowledge", func(int) map[string]any {
			time.Sleep(80 * time.Second)
			return map[string]any{
				"display_type": "search_results", "query": "compare", "mode": "semantic", "count": 2,
				"knowledge_base_ids": []string{"kb-a", "kb-b"},
				"results": []map[string]any{
					{
						"knowledge_id": "doc-a", "knowledge_base_id": "kb-a", "chunk_id": "chunk-a",
						"chunk_type": "text", "content": "Verified A",
					},
					{
						"knowledge_id": "doc-b", "knowledge_base_id": "kb-b", "chunk_id": "chunk-b",
						"chunk_type": "text", "content": "Verified B",
					},
				},
			}
		})
		read := newResultSequenceTool("read_document", func(int) map[string]any {
			return map[string]any{"content": "required document body"}
		})
		e.toolRegistry.RegisterTool(search)
		e.toolRegistry.RegisterTool(read)
		e.toolRegistry.RegisterTool(newCountingTool("other_tool"))
		e.SetSteerSink(&ordinaryWindowSteer{started: started, at: 1000 * time.Second})
		var first sync.Once
		e.eventBus.On(event.EventAgentFinalAnswer, func(ctx context.Context, evt event.Event) error {
			work, stop := event.PublicationContext(ctx, root)
			defer stop()
			if err := scope.ValidateOutput(work); err != nil {
				return err
			}
			return event.CommitPublication(work, func() error {
				if evt.Data.(event.AgentFinalAnswerData).Content != "" {
					first.Do(func() { close(model.inner.firstPublished) })
				}
				return nil
			})
		})
		entered, returned, release := make(chan time.Time, 1), make(chan time.Time, 1), make(chan struct{})
		var once, unblock sync.Once
		logs.onLog = func() {
			once.Do(func() {
				entered <- time.Now()
				<-release
				returned <- time.Now()
			})
		}
		finished := make(chan struct{})
		var state *types.AgentState
		var executeErr error
		go func() {
			defer close(finished)
			state, executeErr = e.executeLoop(root, &types.AgentState{}, "compare both", emptyMessages(), nil, "s", "m")
		}()
		cleanup := func() bool {
			unblock.Do(func() { close(release) })
			cancel()
			select {
			case <-finished:
				return true
			case <-time.After(360 * time.Second):
				t.Errorf("engine did not return after cancellation and hook release")
				return false
			}
		}
		defer cleanup()
		var enteredAt time.Time
		select {
		case enteredAt = <-entered:
		case <-finished:
			t.Fatalf("engine returned before summary hook: %v", executeErr)
		case <-time.After(360 * time.Second):
			if cleanup() {
				t.Fatalf("missing summary hook; engine result after cleanup: %v", executeErr)
			}
			t.Fatal("missing summary hook and engine cleanup did not finish")
		}
		time.Sleep(20 * time.Second)
		unblock.Do(func() { close(release) })
		var returnedAt time.Time
		select {
		case returnedAt = <-returned:
		case <-time.After(360 * time.Second):
			if cleanup() {
				t.Fatalf("summary hook did not return after release; engine result: %v", executeErr)
			}
			t.Fatal("summary hook and engine failed to return")
		}
		select {
		case <-finished:
		case <-time.After(360 * time.Second):
			if cleanup() {
				t.Fatalf("engine return required cleanup after hook: %v", executeErr)
			}
			t.Fatal("engine did not finish")
		}
		select {
		case <-model.inner.finished:
		case <-time.After(360 * time.Second):
			t.Fatalf("second stream did not exit; engine result: %v", executeErr)
		}
		model.mu.Lock()
		requests := append([]ordinaryFollowingRequest(nil), model.requests...)
		model.mu.Unlock()
		t.Logf("requests=%+v hook=%s..%s err=%v", requests, enteredAt.Sub(started), returnedAt.Sub(started), executeErr)
		cutoff := started.Add(180 * time.Second)
		require.True(t, enteredAt.Before(cutoff))
		require.False(t, returnedAt.Before(cutoff), "the real logger hook crosses the original cutoff")
		require.NoError(t, executeErr)
		require.True(t, state.IsComplete)
		require.Equal(t, 1, search.count())
		require.Equal(t, 1, read.count())
		require.Len(t, requests, 3)
		require.Equal(t, started.Add(170*time.Second), requests[2].at)
		require.Equal(t, "", requests[2].choice, "the third request is ordinary, not forced synthesis")
		require.Positive(t, requests[2].tools)
		require.Zero(t, model.inner.forced)
	})
}

type ordinaryFollowingRequest struct {
	at     time.Time
	choice string
	tools  int
}

type ordinaryFollowingChat struct {
	inner    ordinaryWindowChat
	mu       sync.Mutex
	requests []ordinaryFollowingRequest
}

func (m *ordinaryFollowingChat) GetModelName() string { return m.inner.GetModelName() }
func (m *ordinaryFollowingChat) GetModelID() string   { return m.inner.GetModelID() }
func (m *ordinaryFollowingChat) Chat(ctx context.Context, messages []chat.Message,
	opts *chat.ChatOptions,
) (*types.ChatResponse, error) {
	return m.inner.Chat(ctx, messages, opts)
}

func (m *ordinaryFollowingChat) ChatStream(ctx context.Context, messages []chat.Message,
	opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	m.mu.Lock()
	m.requests = append(m.requests, ordinaryFollowingRequest{
		at: time.Now(), choice: opts.ToolChoice, tools: len(opts.Tools),
	})
	m.mu.Unlock()
	return m.inner.ChatStream(ctx, messages, opts)
}
