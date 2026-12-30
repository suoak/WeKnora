package agent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// These are behavioral regressions against the existing engine API. They do
// not depend on the proposed controller, replace authorization, or prewarm it.
type ordinaryWindowChat struct {
	mu             sync.Mutex
	mode           string
	started        time.Time
	calls, forced  int
	first, closed  time.Time
	firstPublished chan struct{}
	finished       chan struct{}
	afterFirst     func()
}

func (*ordinaryWindowChat) GetModelName() string { return "ordinary-window-fixture" }
func (*ordinaryWindowChat) GetModelID() string   { return "ordinary-window-fixture" }
func (*ordinaryWindowChat) Chat(context.Context, []chat.Message, *chat.ChatOptions) (*types.ChatResponse, error) {
	panic("unexpected non-stream request")
}

func (m *ordinaryWindowChat) wait(ctx context.Context, at time.Duration) bool {
	delay := time.Until(m.started.Add(at))
	if delay <= 0 {
		return ctx.Err() == nil
	}
	select {
	case <-time.After(delay):
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

func (m *ordinaryWindowChat) ChatStream(ctx context.Context, _ []chat.Message,
	opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	m.mu.Lock()
	call := m.calls
	m.calls++
	if opts != nil && opts.ToolChoice == "none" {
		m.forced++
	}
	m.mu.Unlock()
	if call == 0 {
		out := make(chan types.StreamResponse, 1)
		out <- retrievalToolResponse("search", "search_knowledge", `{"query":"compare"}`).chunks[0]
		close(out)
		return out, nil
	}
	if call == 2 && (m.mode == "before_tool" || m.mode == "before_steer") {
		if !m.wait(ctx, 176*time.Second) {
			return nil, ctx.Err()
		}
		out := make(chan types.StreamResponse, 1)
		out <- types.StreamResponse{
			ResponseType: types.ResponseTypeAnswer,
			Content:      `Revised verified answer <ref id="c1"/>.`, Done: true, FinishReason: "stop",
			Usage: &types.TokenUsage{TotalTokens: 11},
		}
		close(out)
		return out, nil
	}
	if call != 1 {
		return nil, fmt.Errorf("unexpected extra logical model call %d", call+1)
	}
	out := make(chan types.StreamResponse)
	go func() {
		defer close(out)
		defer close(m.finished)
		defer func() { m.closed = time.Now() }()
		send := func(frame types.StreamResponse) bool {
			select {
			case <-ctx.Done():
				return false
			case out <- frame:
				return true
			}
		}
		if m.mode == "no_progress" {
			<-ctx.Done()
			return
		}
		firstAt := 160 * time.Second
		if m.mode == "at_cutoff" {
			firstAt = 180 * time.Second
		}
		if !m.wait(ctx, firstAt) {
			return
		}
		first := types.StreamResponse{
			ResponseType: types.ResponseTypeAnswer,
			Content:      `Verified answer <ref id="c1"/>. `,
		}
		if m.mode == "thinking_only" {
			first.ResponseType, first.Content = types.ResponseTypeThinking, "still deciding"
		}
		if m.mode == "empty_only" {
			first.Content = " \n"
		}
		m.first = time.Now()
		if !send(first) {
			return
		}
		if m.mode == "thinking_only" || m.mode == "empty_only" || m.mode == "at_cutoff" {
			<-ctx.Done()
			return
		}
		select {
		case <-m.firstPublished:
		case <-ctx.Done():
			return
		}
		if m.mode == "before_tool" {
			if m.wait(ctx, 170*time.Second) {
				send(retrievalToolResponse("required-read", "read_document", `{"id":"doc-a"}`).chunks[0])
			}
			return
		}
		if m.mode == "before_steer" {
			if m.wait(ctx, 175*time.Second) {
				send(types.StreamResponse{
					ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: "stop",
					Usage: &types.TokenUsage{TotalTokens: 7},
				})
			}
			return
		}
		if !m.wait(ctx, 190*time.Second) {
			return
		}
		if m.afterFirst != nil {
			m.afterFirst()
		}
		if m.mode == "late_tool" {
			send(retrievalToolResponse("too-late", "read_document", `{"id":"doc-a"}`).chunks[0])
			return
		}
		if !send(types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: "Continued verified body. "}) {
			return
		}
		if m.mode == "window_limit" || m.mode == "overall_limit" {
			<-ctx.Done()
			return
		}
		if m.wait(ctx, 200*time.Second) {
			if !send(types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: "stop"}) {
				return
			}
			send(types.StreamResponse{
				ResponseType: types.ResponseTypeAnswer,
				Usage:        &types.TokenUsage{TotalTokens: 17},
			})
		}
	}()
	return out, nil
}

type ordinaryWindowSteer struct {
	mu        sync.Mutex
	started   time.Time
	at        time.Duration
	consumed  bool
	persisted int
}

func (s *ordinaryWindowSteer) PollSteer(context.Context, string, string, int) ([]map[string]interface{}, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.consumed && time.Since(s.started) >= s.at {
		return []map[string]interface{}{{"id": "queued", "content": "Apply the additional instruction"}}, 1, nil
	}
	return nil, 0, nil
}

func (s *ordinaryWindowSteer) PersistSteerMessage(context.Context, string, string, string, string,
	types.MentionedItems, string,
) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.consumed = true
	s.persisted++
	return "queued-user-message"
}

func TestOrdinaryAnswerWindowContinuityAndBoundaries(t *testing.T) {
	for _, mode := range []string{
		"continuous", "before_tool", "before_steer", "late_tool", "late_steer",
		"no_progress", "thinking_only", "empty_only", "at_cutoff", "unqualified", "pending_before_cutoff",
		"window_limit", "overall_limit",
		"parent_cancel", "parent_deadline", "revoke_uncited", "uncited_version", "mixed_denial",
	} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { runOrdinaryAnswerWindow(t, mode) })
		})
	}
}

func runOrdinaryAnswerWindow(t *testing.T, mode string) {
	t.Helper()
	root, scope, _, members, _, docs, _, _ := answerRefsScopedFixture(t)
	parent, cancel := context.WithCancel(root)
	defer cancel()
	start := time.Now()
	if mode == "parent_deadline" {
		var stop context.CancelFunc
		parent, stop = context.WithDeadline(parent, start.Add(185*time.Second))
		defer stop()
	}
	model := &ordinaryWindowChat{
		mode: mode, started: start,
		firstPublished: make(chan struct{}), finished: make(chan struct{}),
	}
	e, _ := retrievalEngineWithModels(t, model)
	e.now = time.Now
	e.config.LLMCallTimeout = 300 // Isolate the existing retrieval/synthesis clocks from the idle watchdog.
	e.retrievalBudgets = retrievalBudgets{
		retrieve: 180 * time.Second, synthesis: 60 * time.Second,
		overall: 240 * time.Second,
	}
	if mode == "overall_limit" {
		e.retrievalBudgets.overall = 200 * time.Second
	}
	search := newResultSequenceTool("search_knowledge", func(int) map[string]any {
		time.Sleep(149 * time.Second)
		data := map[string]any{"results": []map[string]any{
			{
				"knowledge_id": "doc-a", "knowledge_base_id": "kb-a", "chunk_id": "chunk-a",
				"chunk_type": "text", "content": "Verified A",
			},
			{
				"knowledge_id": "doc-b", "knowledge_base_id": "kb-b", "chunk_id": "chunk-b",
				"chunk_type": "text", "content": "Verified B",
			},
		}}
		if mode == "unqualified" {
			data["truncated"] = true
		}
		return data
	})
	read := newResultSequenceTool("read_document", func(int) map[string]any {
		return map[string]any{"content": "required document body"}
	})
	e.toolRegistry.RegisterTool(search)
	e.toolRegistry.RegisterTool(read)
	e.toolRegistry.RegisterTool(newCountingTool("other_tool")) // Reserve must not preempt this ordinary round.
	steer := &ordinaryWindowSteer{started: start, at: 1000 * time.Second}
	if mode == "before_steer" || mode == "pending_before_cutoff" {
		steer.at = 170 * time.Second
	}
	if mode == "late_steer" {
		steer.at = 185 * time.Second
	}
	e.SetSteerSink(steer)
	if mode == "parent_cancel" {
		go func() { time.Sleep(170 * time.Second); cancel() }()
	}
	model.afterFirst = func() {
		switch mode {
		case "revoke_uncited", "mixed_denial":
			delete(members, 2)
		case "uncited_version":
			docs[1].UpdatedAt = docs[1].UpdatedAt.Add(time.Second)
		}
	}
	var body strings.Builder
	done, refs := 0, 0
	var published sync.Once
	gate := func(ctx context.Context, appendFrame func() error) error {
		work, stop := event.PublicationContext(ctx, root)
		defer stop()
		if err := scope.ValidateOutput(work); err != nil {
			if mode == "mixed_denial" {
				return fmt.Errorf("%w: %w", err, context.DeadlineExceeded)
			}
			return err
		}
		return event.CommitPublication(work, appendFrame)
	}
	e.eventBus.On(event.EventAgentFinalAnswer, func(ctx context.Context, evt event.Event) error {
		data := evt.Data.(event.AgentFinalAnswerData)
		return gate(ctx, func() error {
			body.WriteString(data.Content)
			if data.Done {
				done++
			} else if data.Content != "" {
				published.Do(func() { close(model.firstPublished) })
			}
			return nil
		})
	})
	e.eventBus.On(event.EventAgentReferences, func(ctx context.Context, _ event.Event) error {
		return gate(ctx, func() error { refs++; return nil })
	})
	state, err := e.executeLoop(parent, &types.AgentState{}, "compare both", emptyMessages(), nil, "s", "m")
	<-model.finished
	t.Logf("mode=%s elapsed=%s first=%s model_closed=%s logical=%d forced=%d read=%d body=%d refs=%d done=%d err=%v",
		mode, time.Since(start), model.first.Sub(start), model.closed.Sub(start),
		model.calls, model.forced, read.count(), body.Len(), refs, done, err)
	positive := mode == "continuous" || mode == "before_tool" || mode == "before_steer"
	if positive {
		require.NoError(t, err)
		require.True(t, state.IsComplete)
		require.NotEmpty(t, state.FinalAnswer)
		require.Len(t, state.KnowledgeRefs, 1)
		require.Equal(t, "doc-a", state.KnowledgeRefs[0].KnowledgeID)
		require.Equal(t, 1, done)
		require.Equal(t, 1, refs)
	} else {
		require.Error(t, err)
		require.False(t, state.IsComplete)
		require.Empty(t, state.FinalAnswer)
		require.Empty(t, state.KnowledgeRefs)
		require.Zero(t, done)
		require.Zero(t, refs)
	}
	if mode == "continuous" {
		require.Equal(t, start.Add(160*time.Second), model.first)
		require.Equal(t, start.Add(200*time.Second), model.closed)
		require.Equal(t, 17, state.TurnUsage.TotalTokens)
	}
	if mode == "before_tool" || mode == "before_steer" {
		require.Equal(t, 3, model.calls)
	} else if mode != "no_progress" && mode != "thinking_only" && mode != "empty_only" &&
		mode != "at_cutoff" && mode != "unqualified" && mode != "pending_before_cutoff" {
		require.Equal(t, 2, model.calls, "a continuing or rejected answer must not start a second synthesis")
	}
	noCandidate := mode == "no_progress" || mode == "thinking_only" || mode == "empty_only" ||
		mode == "at_cutoff" || mode == "unqualified" || mode == "pending_before_cutoff"
	if noCandidate {
		require.Equal(t, 3, model.calls, "the original unreserved fallback is still admitted once")
		require.Equal(t, 1, model.forced)
	} else {
		require.Zero(t, model.forced)
	}
	if mode == "before_tool" {
		require.Equal(t, 1, read.count())
		require.Equal(t, start.Add(180*time.Second), read.deadlines[0])
	} else {
		require.Zero(t, read.count())
	}
	if mode == "revoke_uncited" || mode == "uncited_version" || mode == "mixed_denial" {
		require.ErrorIs(t, err, access.ErrForbidden)
	}
	if mode == "parent_cancel" {
		require.ErrorIs(t, err, context.Canceled)
	}
	limits := map[string]time.Duration{
		"no_progress": 180 * time.Second, "thinking_only": 180 * time.Second,
		"empty_only": 180 * time.Second, "at_cutoff": 180 * time.Second,
		"unqualified": 180 * time.Second, "pending_before_cutoff": 180 * time.Second,
		"window_limit": 220 * time.Second, "overall_limit": 200 * time.Second,
		"parent_cancel": 170 * time.Second, "parent_deadline": 185 * time.Second,
	}
	if limit, ok := limits[mode]; ok {
		require.Equal(t, start.Add(limit), model.closed)
	}
}
