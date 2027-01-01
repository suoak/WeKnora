package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/agent"
	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/stream"
	"github.com/Tencent/WeKnora/internal/synthesistiming"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type ordinaryLiveGuardKey struct{}

// Delays are synthetic dependency latency, not measured provider performance.
// The marker distinguishes the real service guard's reads from publications.
type ordinaryLiveDocuments struct {
	access.WebDocumentLookup
	delay time.Duration
	guard atomic.Int64
}

func (d *ordinaryLiveDocuments) GetKnowledgeByIDOnly(ctx context.Context, id string) (*types.Knowledge, error) {
	if ctx.Value(ordinaryLiveGuardKey{}) == true {
		d.guard.Add(1)
		select {
		case <-time.After(d.delay / 2): // Each proof validates both observed documents.
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return d.WebDocumentLookup.GetKnowledgeByIDOnly(ctx, id)
}

type ordinaryLiveChat struct {
	synthesisGuardProvider
	start         time.Time
	calls, forced int
	finished      chan struct{}
	workers       sync.WaitGroup
}

func (p *ordinaryLiveChat) ChatStream(ctx context.Context, _ []chat.Message,
	opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	call := p.calls
	p.calls++
	if opts != nil && opts.ToolChoice == "none" {
		p.forced++
	}
	out := make(chan types.StreamResponse)
	p.workers.Add(1)
	go func() {
		defer p.workers.Done()
		defer close(out)
		send := func(frame types.StreamResponse) bool {
			select {
			case out <- frame:
				return true
			case <-ctx.Done():
				return false
			}
		}
		if call == 0 {
			send(types.StreamResponse{
				ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: "tool_calls",
				ToolCalls: []types.LLMToolCall{{ID: "search", Type: "function", Function: types.FunctionCall{
					Name: "search_knowledge", Arguments: `{"query":"compare"}`,
				}}}, Usage: &types.TokenUsage{TotalTokens: 3},
			})
			return
		}
		if call != 1 {
			send(types.StreamResponse{
				ResponseType: types.ResponseTypeAnswer,
				Content:      "unexpected fallback", Done: true, FinishReason: "stop",
			})
			return // Independent call-count assertions diagnose this without double-closing finished.
		}
		defer close(p.finished)
		select {
		case <-time.After(time.Until(p.start.Add(149 * time.Second))):
		case <-ctx.Done():
			return
		}
		text := []rune(strings.Repeat("合", 500) + `<ref id="c1"/>`)
		text = append(text, []rune(strings.Repeat("。", 524-len(text)))...)
		for i := 0; i < 24; i++ {
			if !send(types.StreamResponse{
				ResponseType: types.ResponseTypeAnswer,
				Content:      string(text[i*len(text)/24 : (i+1)*len(text)/24]),
			}) {
				return
			}
		}
		send(types.StreamResponse{
			ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: "stop",
			Usage: &types.TokenUsage{TotalTokens: 27},
		})
	}()
	return out, nil
}

type ordinaryLiveGuard struct {
	inner  chat.Chat
	traces []*synthesistiming.Collector
}

func (g *ordinaryLiveGuard) GetModelName() string { return g.inner.GetModelName() }
func (g *ordinaryLiveGuard) GetModelID() string   { return g.inner.GetModelID() }
func (g *ordinaryLiveGuard) Chat(ctx context.Context, messages []chat.Message,
	opts *chat.ChatOptions,
) (*types.ChatResponse, error) {
	return g.inner.Chat(ctx, messages, opts)
}

func (g *ordinaryLiveGuard) ChatStream(ctx context.Context, messages []chat.Message,
	opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	ctx, trace := synthesistiming.Begin(ctx)
	g.traces = append(g.traces, trace)
	return g.inner.ChatStream(context.WithValue(ctx, ordinaryLiveGuardKey{}, true), messages, opts)
}

type ordinaryLiveSteer struct {
	windowSteer
	checks atomic.Int64
	store  *stream.MemoryStreamManager
}

func (s *ordinaryLiveSteer) HasPendingSteer(ctx context.Context, session, message string) (bool, error) {
	s.checks.Add(1)
	if s.store != nil {
		events, err := s.store.ReadSteerEventsStrict(ctx, session, message)
		if err != nil {
			return false, err
		}
		for _, evt := range events {
			if evt.Data["delivery"] != "after" && evt.Data["consumed"] != true {
				return true, nil
			}
		}
	}
	return s.windowSteer.HasPendingSteer(ctx, session, message)
}

// A failed first request need not create the second stream's finished channel.
// Cancel before joining workers on failure; neither wait can hide the actual
// engine error behind a test deadlock. The provider itself honors ctx.
func joinOrdinaryLiveProvider(p *ordinaryLiveChat, cancel context.CancelFunc, executionErr error) error {
	var failure error
	if p.calls < 2 {
		failure = fmt.Errorf("second model call not entered: calls=%d execution_error=%v", p.calls, executionErr)
	} else {
		select {
		case <-p.finished:
		case <-time.After(time.Second):
			failure = fmt.Errorf("second model call did not finish: execution_error=%v", executionErr)
		}
	}
	if failure != nil {
		cancel()
	}
	joined := make(chan struct{})
	go func() { p.workers.Wait(); close(joined) }()
	select {
	case <-joined:
		return failure
	case <-time.After(time.Second):
		cancel()
		return fmt.Errorf("provider cleanup timed out: join_error=%v execution_error=%v", failure, executionErr)
	}
}

func TestOrdinaryLiveJoinReportsEarlierFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		provider := &ordinaryLiveChat{calls: 1, finished: make(chan struct{})}
		provider.workers.Add(1)
		go func() { defer provider.workers.Done(); <-ctx.Done() }()
		start := time.Now()
		err := joinOrdinaryLiveProvider(provider, cancel, errors.New("synthetic first-call failure"))
		require.ErrorContains(t, err, "second model call not entered")
		require.ErrorContains(t, err, "synthetic first-call failure")
		require.LessOrEqual(t, time.Since(start), time.Second)
	})
}

func TestOrdinaryCoalesceLiveSingleSlotGuard(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		guard, downstream, proofDelay time.Duration
	}{
		{"below_80ms", 40 * time.Millisecond, 0, 0},
		{"above_80ms", 120 * time.Millisecond, 0, 0},
		{"simulated_830ms_guard_no_gain", 830 * time.Millisecond, 0, 0},
		{"simulated_830ms_guard_plus_4s_publication", 830 * time.Millisecond, 4 * time.Second, 0},
		{"simulated_830ms_guard_plus_4s_prewrite_proof", 830 * time.Millisecond, 0, 4 * time.Second},
		{"slow_downstream", 0, 4 * time.Second, 0},
		{"stop", 120 * time.Millisecond, 0, 0},
		{"revoked", 120 * time.Millisecond, 0, 0},
		{"unknown_ack", 120 * time.Millisecond, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root, _, reads := windowGuardScope(t)
				root, cancel := context.WithCancel(root)
				defer cancel()
				ws, err := access.WebWorkspaceAccessFromContext(root)
				require.NoError(t, err)
				kb, err := reads.GetKnowledgeBaseByIDOnly(root, "timing-kb")
				require.NoError(t, err)
				docs := &ordinaryLiveDocuments{WebDocumentLookup: reads, delay: tc.guard}
				scope, err := access.NewWebKnowledgeReadScope(root, ws, []*types.KnowledgeBase{kb}, reads, reads, docs)
				require.NoError(t, err)
				for _, id := range []string{"cited", "uncited"} {
					doc, err := reads.GetKnowledgeByIDOnly(root, id)
					require.NoError(t, err)
					require.NoError(t, scope.CheckDocument(root, doc))
				}
				root, err = scope.Context(root)
				require.NoError(t, err)
				start := time.Now()
				provider := &ordinaryLiveChat{start: start, finished: make(chan struct{})}
				guard := &ordinaryLiveGuard{inner: &webKnowledgeGuardedChat{inner: provider}}
				registry := agenttools.NewToolRegistry()
				search := &windowSearch{BaseTool: agenttools.NewBaseTool("search_knowledge", "synthetic",
					json.RawMessage(`{"type":"object"}`))}
				registry.RegisterTool(search)
				bus := event.NewEventBus()
				engine := agent.NewAgentEngine(&types.AgentConfig{MaxIterations: 10},
					guard, registry, bus, nil, nil, "s", "")
				require.NotNil(t, engine)
				store := stream.NewMemoryStreamManager()
				// The real queue contains an after-turn event, which cannot be
				// consumed or mistaken for a live inject. The production handler
				// sink is separately exercised in the session package.
				require.NoError(t, store.AppendSteerEvents(root, "s", "m", []interfaces.StreamEvent{{
					ID: "after-turn", Type: types.ResponseTypeSteer,
					Data: map[string]interface{}{"delivery": "after", "content": "synthetic queued input"},
				}}))
				steer := &ordinaryLiveSteer{store: store}
				engine.SetSteerSink(steer)
				var body strings.Builder
				var completion *event.AgentCompleteData
				bodyCalls, proofs, writes, done, refs, fresh := 0, 0, 0, 0, 0, 0
				bus.On(event.EventAgentComplete, func(_ context.Context, evt event.Event) error {
					data := evt.Data.(event.AgentCompleteData)
					completion = &data
					return nil
				})
				ack := errors.New("synthetic unknown acknowledgement")
				publish := func(phase context.Context, appendFrame func() error) error {
					return ordinaryLivePublication(phase, root, tc.downstream, func(work context.Context) error {
						proofs++
						if err := scope.ValidateOutput(work); err != nil {
							return err
						}
						// Retain the old prewrite position as a distinct slow-proof
						// experiment, including its exact-fresh retry observation.
						if tc.proofDelay > 0 {
							time.Sleep(tc.proofDelay)
						}
						return nil
					}, appendFrame, func() { fresh++ })
				}
				bus.On(event.EventAgentFinalAnswer, func(ctx context.Context, evt event.Event) error {
					data := evt.Data.(event.AgentFinalAnswerData)
					if !data.Done && data.Content != "" {
						bodyCalls++
					}
					return publish(ctx, func() error {
						if data.Done {
							done++
						} else {
							body.WriteString(data.Content)
							if tc.name == "unknown_ack" && bodyCalls == 2 {
								return ack // The write may have happened; never acknowledge or replay it.
							}
							writes++
							if writes == 1 && tc.name == "stop" {
								cancel()
							}
							if writes == 1 && tc.name == "revoked" {
								reads.removed.Store(true)
							}
						}
						return nil
					})
				})
				bus.On(event.EventAgentReferences, func(ctx context.Context, _ event.Event) error {
					return publish(ctx, func() error { refs++; return nil })
				})
				state, err := engine.Execute(root, "s", "m", "compare", nil)
				require.NoError(t, joinOrdinaryLiveProvider(provider, cancel, err))
				synctest.Wait()
				var guardFrames int64
				for _, trace := range guard.traces {
					fields := trace.Close(err != nil, false)
					guardFrames += fields["guard_validate_frame_finished"].(int64)
				}
				failed := tc.name == "stop" || tc.name == "revoked" || tc.name == "unknown_ack"
				require.NotNil(t, completion)
				billed := 0
				if usage, ok := completion.Usage.(*types.TokenUsage); ok && usage != nil {
					billed = usage.TotalTokens
				}
				t.Logf("mode=%s elapsed=%s calls=%d forced=%d guard_frames=%d guard_docs=%d queue=%d "+
					"body_publications=%d publication_proofs=%d writes=%d done=%d refs=%d "+
					"billed=%d fresh=%d read_vector=%v",
					tc.name, time.Since(start), provider.calls, provider.forced, guardFrames, docs.guard.Load(),
					steer.checks.Load(), bodyCalls, proofs, writes, done, refs, billed, fresh, reads.snapshot())
				require.Equal(t, 2, provider.calls)
				require.Zero(t, provider.forced)
				require.Equal(t, int64(1), search.calls.Load())
				require.Greater(t, steer.checks.Load(), int64(0), "the real strict queue seam must be exercised")
				if failed {
					require.Error(t, err)
					require.Empty(t, completion.FinalAnswer)
					require.Empty(t, completion.KnowledgeRefs)
					require.NotNil(t, completion.Failure)
					require.Zero(t, done)
					require.Zero(t, refs)
					if tc.name == "unknown_ack" {
						require.ErrorIs(t, err, ack)
					}
				} else {
					require.NoError(t, err)
					require.True(t, state.IsComplete)
					require.Equal(t, state.FinalAnswer, body.String())
					require.Len(t, state.KnowledgeRefs, 1)
					require.Equal(t, "cited", state.KnowledgeRefs[0].KnowledgeID)
					require.Equal(t, 30, state.TurnUsage.TotalTokens)
					require.Equal(t, int64(26), guardFrames, "each original frame still receives the real guard")
					require.Equal(t, 1, done)
					require.Equal(t, 1, refs)
					require.Less(t, time.Since(start), 240*time.Second)
					if tc.name == "below_80ms" || tc.name == "slow_downstream" ||
						tc.name == "simulated_830ms_guard_plus_4s_publication" || tc.proofDelay > 0 {
						require.Less(t, bodyCalls, 24)
					} else {
						require.Equal(t, 24, bodyCalls, "slow guard with fast writer has no expected batching gain")
					}
					// This natural-latency comparison may finish before retrieval.
					// The separate FreshContract test forces and asserts the crossing.
				}
				queued, queueErr := store.ReadSteerEventsStrict(t.Context(), "s", "m")
				require.NoError(t, queueErr)
				require.Len(t, queued, 1, "strict snapshots must not consume queued after-turn input")
				settled := bodyCalls
				time.Sleep(time.Second)
				require.Equal(t, settled, bodyCalls, "no asynchronous publication or replay")
			})
		})
	}
}
