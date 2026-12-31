package service

import (
	"context"
	"encoding/json"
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
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type windowMembership struct {
	*synthesisGuardReads
	removed atomic.Bool
	denied  atomic.Bool
}

func (f *windowMembership) GetMembership(ctx context.Context, user string, tenant uint64) (*types.TenantMember, error) {
	member, err := f.synthesisGuardReads.GetMembership(ctx, user, tenant)
	if f.removed.Load() {
		f.denied.Store(true)
		return nil, access.ErrForbidden
	}
	return member, err
}

func windowGuardScope(t *testing.T) (context.Context, *access.WebKnowledgeReadScope, *windowMembership) {
	t.Helper()
	f := &windowMembership{synthesisGuardReads: &synthesisGuardReads{}}
	ctx := types.WithCaller(t.Context(), types.Caller{
		UserID: "timing-user", TenantID: 1, Role: types.TenantRoleViewer,
	})
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: "timing-user"})
	ctx = types.WithExecutionTenant(ctx, 1)
	ws, err := access.NewWebWorkspaceAccessResolver(f, f, f).Resolve(ctx,
		&types.KnowledgeScope{Mode: types.KnowledgeScopeModeCurrentWorkspace})
	require.NoError(t, err)
	ctx, err = ws.Context(ctx)
	require.NoError(t, err)
	kb, err := f.GetKnowledgeBaseByIDOnly(ctx, "timing-kb")
	require.NoError(t, err)
	scope, err := access.NewWebKnowledgeReadScope(ctx, ws, []*types.KnowledgeBase{kb}, f, f, f)
	require.NoError(t, err)
	for _, id := range []string{"cited", "uncited"} {
		doc, err := f.GetKnowledgeByIDOnly(ctx, id)
		require.NoError(t, err)
		require.NoError(t, scope.CheckDocument(ctx, doc))
	}
	ctx, err = scope.Context(ctx)
	require.NoError(t, err)
	return ctx, scope, f
}

type windowSearch struct {
	agenttools.BaseTool
	calls atomic.Int64
}

func (s *windowSearch) Execute(ctx context.Context, _ json.RawMessage) (*types.ToolResult, error) {
	s.calls.Add(1)
	select {
	case <-time.After(80 * time.Second):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	rows := []map[string]any{}
	for _, id := range []string{"cited", "uncited"} {
		rows = append(rows, map[string]any{
			"knowledge_id": id, "knowledge_base_id": "timing-kb", "chunk_id": "chunk-" + id,
			"chunk_type": "text", "content": "verified " + id,
		})
	}
	return &types.ToolResult{Success: true, Output: "verified source bodies", Data: map[string]any{
		"display_type": "search_results", "mode": "semantic", "query": "compare",
		"knowledge_base_ids": []string{"timing-kb"}, "count": len(rows), "results": rows,
	}}, nil
}

type windowSteer struct {
	pending  atomic.Bool
	consumed atomic.Int64
}

func (s *windowSteer) HasPendingSteer(context.Context, string, string) (bool, error) {
	return s.pending.Load(), nil
}

func (s *windowSteer) PollSteer(context.Context, string, string, int) ([]map[string]interface{}, int, error) {
	if s.pending.Load() {
		return []map[string]interface{}{{"id": "late", "content": "additional instruction"}}, 1, nil
	}
	return nil, 0, nil
}

func (s *windowSteer) PersistSteerMessage(context.Context, string, string, string, string,
	types.MentionedItems, string,
) string {
	s.pending.Store(false)
	s.consumed.Add(1)
	return "late-user-message"
}

type windowGuardProvider struct {
	synthesisGuardProvider
	mu         sync.Mutex
	calls      int
	forced     int
	start      time.Time
	mode       string
	beforeLate func()
	delivered  bool
	finished   chan struct{}
}

func (p *windowGuardProvider) ChatStream(ctx context.Context, _ []chat.Message,
	opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	p.mu.Lock()
	call := p.calls
	p.calls++
	if opts != nil && opts.ToolChoice == "none" {
		p.forced++
	}
	p.mu.Unlock()
	out := make(chan types.StreamResponse)
	go func() {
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
				}}},
			})
			return
		}
		if call != 1 {
			// Accept unexpected attempts, then let independent call-count assertions fail.
			send(types.StreamResponse{
				ResponseType: types.ResponseTypeAnswer,
				Content:      "unexpected fallback", Done: true, FinishReason: "stop",
			})
			return
		}
		defer close(p.finished)
		for _, at := range []time.Duration{160 * time.Second, 190 * time.Second, 200 * time.Second} {
			select {
			case <-time.After(time.Until(p.start.Add(at))):
			case <-ctx.Done():
				return
			}
			frame := types.StreamResponse{ResponseType: types.ResponseTypeAnswer}
			switch at {
			case 160 * time.Second:
				frame.Content = `Verified <ref id="c1"/>. `
			case 190 * time.Second:
				if p.beforeLate != nil {
					p.beforeLate()
				}
				frame.Content = "Same-stream continuation."
				if p.mode == "late_tool" {
					frame.ToolCalls = []types.LLMToolCall{{ID: "late", Type: "function", Function: types.FunctionCall{
						Name: "search_knowledge", Arguments: `{"query":"too late"}`,
					}}}
				}
				if p.mode == "provider_error" || p.mode == "provider_incomplete" {
					frame.ResponseType, frame.Content = types.ResponseTypeError, "fixture provider failure"
					frame.Done, frame.Usage = true, &types.TokenUsage{TotalTokens: 13}
					if p.mode == "provider_incomplete" {
						frame.ResponseType, frame.Content = types.ResponseTypeAnswer, ""
						frame.FinishReason = types.FinishReasonIncomplete
					}
				}
			case 200 * time.Second:
				frame.Done, frame.FinishReason = true, "stop"
			}
			ok := send(frame)
			if at == 190*time.Second {
				p.delivered = ok
			}
			if !ok {
				return
			}
			if at == 190*time.Second && (p.mode == "provider_error" || p.mode == "provider_incomplete") {
				return
			}
		}
		send(types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Usage: &types.TokenUsage{TotalTokens: 17}})
	}()
	return out, nil
}

func TestOrdinaryAnswerWindowRealWebGuard(t *testing.T) {
	for _, mode := range []string{
		"success", "membership", "uncited_version", "late_tool", "late_steer", "parent_cancel",
		"provider_error", "provider_incomplete",
	} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root, scope, reads := windowGuardScope(t)
				root, cancel := context.WithCancel(root)
				defer cancel()
				start := time.Now()
				steer := &windowSteer{}
				provider := &windowGuardProvider{start: start, mode: mode, finished: make(chan struct{})}
				provider.beforeLate = func() {
					reads.mu.Lock()
					reads.changed = mode == "uncited_version"
					reads.mu.Unlock()
					reads.removed.Store(mode == "membership")
					steer.pending.Store(mode == "late_steer")
				}
				if mode == "parent_cancel" {
					go func() { time.Sleep(170 * time.Second); cancel() }()
				}
				registry := agenttools.NewToolRegistry()
				search := &windowSearch{BaseTool: agenttools.NewBaseTool("search_knowledge", "test",
					json.RawMessage(`{"type":"object"}`))}
				registry.RegisterTool(search)
				bus := event.NewEventBus()
				engine := agent.NewAgentEngine(&types.AgentConfig{MaxIterations: 10},
					&webKnowledgeGuardedChat{inner: provider}, registry, bus, nil, nil, "s", "")
				require.NotNil(t, engine)
				engine.SetSteerSink(steer)
				var firstID, doneID, body string
				refs := 0
				var completion *event.AgentCompleteData
				var errorEvents []event.ErrorData
				bus.On(event.EventAgentComplete, func(_ context.Context, evt event.Event) error {
					data := evt.Data.(event.AgentCompleteData)
					completion = &data
					return nil
				})
				bus.On(event.EventError, func(_ context.Context, evt event.Event) error {
					errorEvents = append(errorEvents, evt.Data.(event.ErrorData))
					return nil
				})
				bus.On(event.EventAgentFinalAnswer, func(ctx context.Context, evt event.Event) error {
					work, stop := event.PublicationContext(ctx, root)
					defer stop()
					if err := scope.ValidateOutput(work); err != nil {
						return err
					}
					return event.CommitPublication(work, func() error {
						data := evt.Data.(event.AgentFinalAnswerData)
						if data.Done {
							doneID = evt.ID
						} else {
							if firstID == "" {
								firstID = evt.ID
							}
							body += data.Content
						}
						return nil
					})
				})
				bus.On(event.EventAgentReferences, func(context.Context, event.Event) error { refs++; return nil })
				state, err := engine.Execute(root, "s", "m", "compare", nil)
				require.GreaterOrEqual(t, provider.calls, 2, "the target second stream actually started")
				select {
				case <-provider.finished:
				case <-time.After(time.Until(start.Add(240 * time.Second))):
					t.Fatal("second provider stream did not exit within the original overall bound")
				}
				t.Logf("mode=%s elapsed=%s logical=%d forced=%d late_delivered=%t first=%q done=%q body=%q reads=%v",
					mode, time.Since(start), provider.calls, provider.forced, provider.delivered,
					firstID, doneID, body, reads.snapshot())
				require.Equal(t, 2, provider.calls)
				require.Equal(t, int64(1), search.calls.Load(), "the delivered late search request never executed")
				require.Zero(t, provider.forced)
				require.NotEmpty(t, firstID)
				require.NotNil(t, completion)
				if mode == "success" {
					require.NoError(t, err)
					require.NotNil(t, state)
					require.True(t, state.IsComplete)
					require.Equal(t, firstID, doneID)
					require.Equal(t, body, state.FinalAnswer)
					require.Len(t, state.KnowledgeRefs, 1)
					require.Equal(t, "cited", state.KnowledgeRefs[0].KnowledgeID)
					require.Equal(t, 17, state.TurnUsage.TotalTokens)
					require.Equal(t, 1, refs)
					require.Nil(t, completion.Failure)
					require.Empty(t, errorEvents)
				} else {
					require.Error(t, err)
					require.Empty(t, completion.FinalAnswer)
					require.Empty(t, completion.KnowledgeRefs)
					require.NotNil(t, completion.Failure)
					require.NotEmpty(t, completion.Failure.Code)
					require.Len(t, errorEvents, 1)
					require.Empty(t, doneID)
					require.Zero(t, refs)
					require.NotContains(t, body, "Same-stream continuation")
				}
				if mode != "parent_cancel" {
					require.True(t, provider.delivered, "late input actually reached the real guard")
				}
				if mode == "membership" {
					require.True(t, reads.denied.Load(), "the real membership dependency rejected a lookup")
				}
				if mode == "late_steer" {
					require.True(t, steer.pending.Load(), "late input remains queued")
					require.Zero(t, steer.consumed.Load(), "a real drain would consume it and is observable")
				}
				if mode == "parent_cancel" {
					require.ErrorIs(t, err, context.Canceled)
				}
				if mode == "provider_error" || mode == "provider_incomplete" {
					usage, ok := completion.Usage.(*types.TokenUsage)
					require.True(t, ok)
					require.Equal(t, 13, usage.TotalTokens)
				}
			})
		})
	}
}
