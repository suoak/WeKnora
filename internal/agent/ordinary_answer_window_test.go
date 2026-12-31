package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// These are behavioral regressions against the existing engine API. They do
// not depend on the proposed controller, replace authorization, or prewarm it.
type ordinaryWindowChat struct {
	mu                sync.Mutex
	mode              string
	started           time.Time
	calls, forced     int
	first, closed     time.Time
	searchErrors      []error
	firstPublished    chan struct{}
	finished          chan struct{}
	afterFirst        func()
	requests          []string
	requestTimes      []time.Time
	lateAttempted     bool
	lateDelivered     bool
	aliveAtFirstLimit bool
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

func (m *ordinaryWindowChat) ChatStream(ctx context.Context, messages []chat.Message,
	opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	encoded, err := json.Marshal(messages)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	call := m.calls
	m.calls++
	m.requests = append(m.requests, string(encoded))
	m.requestTimes = append(m.requestTimes, time.Now())
	if opts != nil && opts.ToolChoice == "none" {
		m.forced++
	}
	m.mu.Unlock()
	if call == 0 {
		out := make(chan types.StreamResponse)
		go func() {
			defer close(out)
			for _, at := range []time.Duration{-39 * time.Second, -9 * time.Second, 0} {
				if !m.wait(ctx, at) {
					return
				}
				frame := types.StreamResponse{ResponseType: types.ResponseTypeThinking, Content: "Choosing sources"}
				if at == 0 {
					frame = retrievalToolResponse("search", "search_knowledge", `{"query":"compare"}`).chunks[0]
				}
				select {
				case out <- frame:
				case <-ctx.Done():
					return
				}
			}
		}()
		return out, nil
	}
	if call >= 2 {
		if !m.wait(ctx, 176*time.Second) {
			return nil, ctx.Err()
		}
		out := make(chan types.StreamResponse, 1)
		answer := `Fallback explicitly limited to retrieved evidence <ref id="c1"/>.`
		if m.mode == "before_tool" || m.mode == "before_steer" {
			answer = `Revised verified answer <ref id="c1"/>.`
		}
		out <- types.StreamResponse{
			ResponseType: types.ResponseTypeAnswer,
			Content:      answer, Done: true, FinishReason: "stop",
			Usage: &types.TokenUsage{TotalTokens: 11},
		}
		close(out)
		return out, nil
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
		if m.mode == "first_body_idle" {
			for _, frame := range []types.StreamResponse{
				{ResponseType: types.ResponseTypeThinking, Content: "still active"},
				{ResponseType: types.ResponseTypeAnswer, Content: " \n"},
				{ResponseType: types.ResponseTypeAnswer, Usage: &types.TokenUsage{TotalTokens: 13}},
			} {
				if !send(frame) {
					return
				}
			}
			<-ctx.Done()
			return
		}
		if m.afterFirst != nil {
			m.afterFirst()
		}
		if m.mode == "late_tool" {
			m.lateAttempted = true
			m.lateDelivered = send(retrievalToolResponse("too-late", "read_document", `{"id":"doc-a"}`).chunks[0])
			return
		}
		m.lateAttempted = true
		m.lateDelivered = send(types.StreamResponse{
			ResponseType: types.ResponseTypeAnswer, Content: "Continued verified body.",
		})
		if !m.lateDelivered {
			return
		}
		if m.mode == "window_limit" || m.mode == "overall_limit" {
			if m.mode == "window_limit" && m.wait(ctx, 220*time.Second) {
				m.aliveAtFirstLimit = ctx.Err() == nil
			}
			<-ctx.Done()
			return
		}
		completedAt := 200 * time.Second
		if m.mode == "progress_past_first_limit" {
			completedAt = 230 * time.Second
		}
		if m.wait(ctx, completedAt) {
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

// HasPendingSteer is a non-consuming snapshot. No event timestamp is used to
// decide whether a queued instruction belongs before or after a deadline.
func (s *ordinaryWindowSteer) HasPendingSteer(context.Context, string, string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.consumed && time.Since(s.started) >= s.at, nil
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
		"window_limit", "overall_limit", "first_body_idle", "progress_past_first_limit",
		"parent_cancel", "parent_deadline", "revoke_uncited", "uncited_version", "mixed_denial",
	} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { runOrdinaryAnswerWindow(t, mode) })
		})
	}
}

func runOrdinaryAnswerWindow(t *testing.T, mode string, configure ...func(*AgentEngine)) {
	t.Helper()
	root, scope, _, members, _, docs, _, _ := answerRefsScopedFixture(t)
	parent, cancel := context.WithCancel(root)
	defer cancel()
	turnStart := time.Now()
	start := turnStart.Add(69 * time.Second) // Retrieval starts after the first active model stream.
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
	e.toolRegistry = agenttools.NewToolRegistry() // The helper already registered a different search.
	e.now = time.Now
	e.retrievalBudgets = retrievalBudgets{
		retrieve: 180 * time.Second, synthesis: 60 * time.Second,
		overall: 240 * time.Second,
	}
	if mode == "overall_limit" {
		e.retrievalBudgets.overall = 200 * time.Second
	}
	var searchStarted, searchEnded time.Time
	var searchContext context.Context
	search := newResultSequenceTool("search_knowledge", func(int) map[string]any {
		searchStarted = time.Now()
		model.searchErrors = append(model.searchErrors, searchContext.Err())
		time.Sleep(80 * time.Second) // Below the default wrapper and real search's 90s ceiling.
		searchEnded = time.Now()
		model.searchErrors = append(model.searchErrors, searchContext.Err())
		data := map[string]any{
			"display_type": "search_results", "query": "compare", "mode": "semantic",
			"knowledge_base_ids": []string{"kb-a", "kb-b"}, "count": 2,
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
		if mode == "unqualified" {
			data["truncated"] = true
		}
		return data
	})
	search.observeContext = func(ctx context.Context) { searchContext = ctx }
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
		go func() { time.Sleep(time.Until(start.Add(170 * time.Second))); cancel() }()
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
	bodies := map[string]string{}
	var firstEventID, doneEventID string
	var rejection error
	var referenceRows []*types.SearchResult
	done, refs := 0, 0
	var published sync.Once
	gate := func(ctx context.Context, appendFrame func() error) error {
		work, stop := event.PublicationContext(ctx, root)
		defer stop()
		if err := scope.ValidateOutput(work); err != nil {
			if mode == "mixed_denial" {
				err = fmt.Errorf("%w: %w", err, context.DeadlineExceeded)
			}
			rejection = err
			return err
		}
		return event.CommitPublication(work, appendFrame)
	}
	e.eventBus.On(event.EventAgentFinalAnswer, func(ctx context.Context, evt event.Event) error {
		data := evt.Data.(event.AgentFinalAnswerData)
		return gate(ctx, func() error {
			body.WriteString(data.Content)
			bodies[evt.ID] += data.Content
			if data.Done {
				done++
				doneEventID = evt.ID
			} else if data.Content != "" {
				published.Do(func() { firstEventID = evt.ID; close(model.firstPublished) })
			}
			return nil
		})
	})
	e.eventBus.On(event.EventAgentReferences, func(ctx context.Context, evt event.Event) error {
		return gate(ctx, func() error {
			refs++
			referenceRows = evt.Data.(event.AgentReferencesData).References.([]*types.SearchResult)
			return nil
		})
	})
	for _, configureEngine := range configure {
		configureEngine(e)
	}
	state, err := e.executeLoop(parent, &types.AgentState{}, "compare both", emptyMessages(), nil, "s", "m")
	if model.calls >= 2 {
		<-model.finished
	}
	t.Logf("mode=%s elapsed=%s first=%s model_closed=%s logical=%d forced=%d read=%d body=%d refs=%d done=%d err=%v",
		mode, time.Since(start), model.first.Sub(start), model.closed.Sub(start),
		model.calls, model.forced, read.count(), body.Len(), refs, done, err)
	t.Logf("synthetic_publication_gate=true storage_seal_exercised=false first_id=%q done_id=%q bodies=%q",
		firstEventID, doneEventID, bodies)
	t.Logf("search_count=%d start=%s end=%s requests_at=%v late_attempted=%t late_delivered=%t rejection=%v",
		search.count(), searchStarted.Sub(start), searchEnded.Sub(start), model.requestTimes,
		model.lateAttempted, model.lateDelivered, rejection)
	pending, peekErr := steer.HasPendingSteer(parent, "s", "m")
	t.Logf("steer_pending=%t persisted=%d consumed=%t snapshot_error=%v",
		pending, steer.persisted, steer.consumed, peekErr)
	require.Equal(t, 1, search.count(), "the custom search, rather than the helper search, executed")
	require.Equal(t, start, searchStarted)
	require.Equal(t, turnStart.Add(149*time.Second), searchEnded)
	require.Equal(t, []error{nil, nil}, model.searchErrors, "search admission and return retain a healthy context")
	require.GreaterOrEqual(t, len(model.requests), 2)
	require.Equal(t, searchEnded, model.requestTimes[1])
	require.Contains(t, model.requests[1], "Verified A")
	require.Contains(t, model.requests[1], "Verified B")
	require.Equal(t, "c1", e.modelContext.ChunkHandle("chunk-a"))
	require.Equal(t, "c2", e.modelContext.ChunkHandle("chunk-b"))
	require.NotEmpty(t, state.RoundSteps)
	require.True(t, completeSearchBatch(state.RoundSteps[0].ToolCalls) == (mode != "unqualified"))
	fallback := mode == "no_progress" || mode == "thinking_only" || mode == "empty_only" ||
		mode == "at_cutoff" || mode == "unqualified"
	positive := mode == "continuous" || mode == "progress_past_first_limit" ||
		mode == "before_tool" || mode == "before_steer" || fallback
	if positive {
		require.NoError(t, err)
		require.True(t, state.IsComplete)
		require.NotEmpty(t, state.FinalAnswer)
		require.Len(t, state.KnowledgeRefs, 1)
		require.Equal(t, "doc-a", state.KnowledgeRefs[0].KnowledgeID)
		require.Equal(t, 1, done)
		require.Equal(t, 1, refs)
		require.Len(t, referenceRows, 1)
		require.Equal(t, "chunk-a", referenceRows[0].ID)
		require.Equal(t, "kb-a", referenceRows[0].KnowledgeBaseID)
		require.Equal(t, "doc-a", referenceRows[0].KnowledgeID)
		require.Equal(t, state.FinalAnswer, bodies[doneEventID], "the final event contains the complete committed body")
	} else {
		require.Error(t, err)
		require.False(t, state.IsComplete)
		require.Empty(t, state.FinalAnswer)
		require.Empty(t, state.KnowledgeRefs)
		require.Zero(t, done)
		require.Zero(t, refs)
	}
	if mode == "continuous" {
		require.NotEmpty(t, firstEventID)
		require.Equal(t, firstEventID, doneEventID)
		require.True(t, model.lateAttempted)
		require.True(t, model.lateDelivered)
		require.Contains(t, state.FinalAnswer, "Continued verified body.")
		require.Equal(t, start.Add(160*time.Second), model.first)
		require.Equal(t, start.Add(200*time.Second), model.closed)
		require.Equal(t, 17, state.TurnUsage.TotalTokens)
	}
	if mode == "progress_past_first_limit" {
		require.Equal(t, firstEventID, doneEventID)
		require.True(t, model.lateDelivered)
		require.Contains(t, state.FinalAnswer, "Continued verified body.")
		require.Equal(t, start.Add(230*time.Second), model.closed)
		require.Equal(t, 17, state.TurnUsage.TotalTokens)
	}
	if mode == "window_limit" {
		require.True(t, model.aliveAtFirstLimit, "the successful 190s body moves the idle bound past 220s")
	}
	if mode == "before_tool" || mode == "before_steer" {
		require.Equal(t, 3, model.calls)
	} else if !fallback {
		require.Equal(t, 2, model.calls, "a continuing or rejected answer must not start a second synthesis")
	}
	if fallback {
		require.Equal(t, 3, model.calls, "the original unreserved fallback is still admitted once")
		require.Equal(t, 1, model.forced)
	} else {
		require.Zero(t, model.forced)
	}
	if mode == "before_steer" {
		require.Equal(t, 1, steer.persisted)
		require.True(t, steer.consumed)
		require.False(t, pending)
		require.Contains(t, model.requests[2], "Apply the additional instruction")
	}
	if mode == "pending_before_cutoff" || mode == "late_steer" {
		require.Zero(t, steer.persisted)
		require.False(t, steer.consumed)
		require.True(t, pending, "a rejected old answer must leave the instruction queued")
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
	if mode == "mixed_denial" {
		require.ErrorIs(t, rejection, access.ErrForbidden, "raw gate classification, before public mapping")
		require.ErrorIs(t, rejection, context.DeadlineExceeded)
	}
	if mode == "late_tool" {
		require.True(t, model.lateAttempted)
		require.True(t, model.lateDelivered, "190s input reached the receiver before explicit rejection")
		require.ErrorContains(t, err, "requested tools after retrieval ended")
	}
	if mode == "parent_cancel" {
		require.ErrorIs(t, err, context.Canceled)
	}
	limits := map[string]time.Duration{
		"no_progress": 180 * time.Second, "thinking_only": 180 * time.Second,
		"empty_only": 180 * time.Second, "at_cutoff": 180 * time.Second,
		"unqualified": 180 * time.Second, "pending_before_cutoff": 180 * time.Second,
		"window_limit": 240 * time.Second, "overall_limit": 200 * time.Second,
		"first_body_idle": 220 * time.Second,
		"parent_cancel":   170 * time.Second, "parent_deadline": 185 * time.Second,
	}
	if limit, ok := limits[mode]; ok {
		require.Equal(t, start.Add(limit), model.closed)
	}
}
