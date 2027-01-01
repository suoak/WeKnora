package agent

import (
	"context"
	"encoding/json"
	"errors"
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

// These scheduling offsets follow the sanitized QA721 round starts, not its
// unavailable payload. The first retrieval batch is anchored at fixture time
// zero; this does not infer a production retrieval-clock origin or revocation.
var ordinaryProofRoundEnds = []time.Duration{
	13662 * time.Millisecond, 28201 * time.Millisecond, 49158 * time.Millisecond,
	73541 * time.Millisecond, 99137 * time.Millisecond, 129273 * time.Millisecond,
	161795 * time.Millisecond,
}

const (
	ordinaryProofFirstBody = `Returned passages <ref id="c1"/>. Unread pages are not covered. `
	ordinaryProofNextBody  = "Continued explanation from those passages."
)

type ordinaryProofChat struct {
	*mockChat
	mu        sync.Mutex
	start     time.Time
	mode      string
	calls     int
	forced    int
	starts    []time.Time
	deadlines []time.Time
	done      []chan struct{}
	closed    map[int]time.Time
	requests  []string
}

func (m *ordinaryProofChat) ChatStream(ctx context.Context, messages []chat.Message,
	opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	encoded, err := json.Marshal(messages)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.calls++
	call := m.calls
	m.starts = append(m.starts, time.Now())
	deadline, _ := ctx.Deadline()
	m.deadlines = append(m.deadlines, deadline)
	m.requests = append(m.requests, string(encoded))
	if opts.ToolChoice == "none" {
		m.forced++
	}
	m.mu.Unlock()
	if opts.ToolChoice == "none" || strings.Contains(string(encoded), generationDecisionPrompt) {
		return nil, errors.New("fixture forbids another decision, retry or forced generation")
	}
	if call <= 7 {
		first := agenttools.ToolSearchKnowledge
		if call == 5 {
			first = agenttools.ToolReadDocument
		}
		args := fmt.Sprintf(`{"query":"lead-%d-a"}`, call)
		if first == agenttools.ToolReadDocument {
			args = `{"id":"doc-a","offset":0,"limit":1}`
		}
		response := retrievalToolResponse(fmt.Sprintf("ordinary-%d-a", call), first, args)
		second := retrievalToolResponse(fmt.Sprintf("ordinary-%d-b", call), agenttools.ToolSearchKnowledge,
			fmt.Sprintf(`{"query":"lead-%d-b"}`, call))
		response.chunks[0].ToolCalls = append(response.chunks[0].ToolCalls, second.chunks[0].ToolCalls...)
		return (&mockChat{responses: []mockResponse{response}}).ChatStream(ctx, messages, opts)
	}
	if call > 8 && (call != 9 || m.mode != "required_page") {
		return nil, errors.New("unexpected ordinary request after the answer opportunity")
	}
	out, finished := make(chan types.StreamResponse), make(chan struct{})
	m.mu.Lock()
	m.done = append(m.done, finished)
	m.mu.Unlock()
	go func() {
		defer close(out)
		defer close(finished)
		defer func() { m.mu.Lock(); m.closed[call] = time.Now(); m.mu.Unlock() }()
		send := func(at time.Duration, frame types.StreamResponse) bool {
			if delay := time.Until(m.start.Add(at)); delay > 0 {
				select {
				case <-time.After(delay):
				case <-ctx.Done():
					return false
				}
			}
			select {
			case out <- frame:
				return true
			case <-ctx.Done():
				return false
			}
		}
		firstAt := 171077 * time.Millisecond
		if call == 9 {
			firstAt = 179 * time.Second
		}
		if !send(firstAt, types.StreamResponse{
			ResponseType: types.ResponseTypeAnswer, Content: ordinaryProofFirstBody,
		}) {
			return
		}
		if m.mode == "required_page" && call == 8 {
			send(178*time.Second, retrievalToolResponse("necessary-next-page", agenttools.ToolReadDocument,
				`{"id":"doc-a","offset":1,"limit":1}`).chunks[0])
			return
		}
		if m.mode == "late_tool" {
			send(181*time.Second, retrievalToolResponse("late-next-page", agenttools.ToolReadDocument,
				`{"id":"doc-a","offset":1,"limit":1}`).chunks[0])
			return
		}
		if m.mode == "idle_limit" {
			<-ctx.Done()
			return
		}
		if !send(179629*time.Millisecond,
			types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: ordinaryProofNextBody}) {
			return
		}
		if m.mode == "incomplete" {
			if delay := time.Until(m.start.Add(183 * time.Second)); delay > 0 {
				select {
				case <-time.After(delay):
				case <-ctx.Done():
				}
			}
			return // EOF without a provider terminal must not become success.
		}
		if m.mode == "overall_limit" {
			for _, at := range []time.Duration{220 * time.Second, 239 * time.Second} {
				if !send(at, types.StreamResponse{
					ResponseType: types.ResponseTypeAnswer, Content: "More scoped body. ",
				}) {
					return
				}
			}
			<-ctx.Done()
			return
		}
		send(200*time.Second, types.StreamResponse{
			ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: "stop",
			Usage: &types.TokenUsage{TotalTokens: 17},
		})
	}()
	return out, nil
}

type ordinaryProofRead struct {
	*resultSequenceTool
	offsets []int
}

func (r *ordinaryProofRead) Execute(ctx context.Context, raw json.RawMessage) (*types.ToolResult, error) {
	var args struct{ Offset int }
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	r.offsets = append(r.offsets, args.Offset)
	return r.resultSequenceTool.Execute(ctx, raw)
}

func TestOrdinaryProofQA721MixedPagePreservesSameStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { runOrdinaryProofWindow(t, "continue") })
}

func TestOrdinaryProofNecessaryPageAndLateTool(t *testing.T) {
	for _, mode := range []string{"required_page", "late_tool"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { runOrdinaryProofWindow(t, mode) })
		})
	}
}

func TestOrdinaryProofFailureRevocationAndLimits(t *testing.T) {
	for _, mode := range []string{
		"incomplete", "initial_denial", "revoked", "mixed_denial", "unknown_write",
		"pending_steer", "parent_cancel", "parent_deadline", "idle_limit", "overall_limit",
	} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { runOrdinaryProofWindow(t, mode) })
		})
	}
}

func TestOrdinaryProofWindowQualificationNeverCreatesCompleteCredit(t *testing.T) {
	for _, mode := range []string{
		"mixed_page", "focused_read", "directory_next_page", "failed", "truncated", "incomplete",
		"partial_failures", "omitted_for_budget",
		"mode_fallbacks", "rerank_degraded", "coverage_incomplete", "coverage_timeout", "acl_denied",
		"metadata_only", "ambiguous_namespace", "missing_type", "proxy", "no_strict_scope", "held_denial",
	} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root, _, _, _, _, _, _, _ := answerRefsScopedFixture(t)
				if mode == "no_strict_scope" {
					root = context.Background()
				}
				e := newTestEngine(t, &mockChat{})
				e.SetSteerSink(&ordinaryWindowSteer{started: time.Now(), at: 1000 * time.Second})
				search, read := requiredReadReserveSearch(), requiredReadReserveRead()
				read.Result.Data["total_chunks"] = 2
				read.Result.Data["next_offset"] = 1
				switch mode {
				case "focused_read":
					read.Result.Data["focus_chunk_id"] = "search-chunk"
				case "directory_next_page":
					read.Name = agenttools.ToolListDocuments
					read.Result.Data = map[string]any{"display_type": "document_info", "next_page": 2}
				case "failed":
					read.Result.Success = false
				case "metadata_only":
					delete(read.Result.Data, "chunks")
				case "ambiguous_namespace":
					read.Result.Data["chunks"].([]map[string]any)[0]["knowledge_base_id"] = "another-kb"
				case "missing_type":
					delete(read.Result.Data["chunks"].([]map[string]any)[0], "chunk_type")
				case "proxy":
					read.Target = &types.ToolCallTarget{Name: agenttools.ToolReadDocument}
				case "mixed_page", "no_strict_scope", "held_denial":
				default:
					read.Result.Data[mode] = true
				}
				state := &types.AgentState{RoundSteps: []types.AgentStep{{ToolCalls: []types.ToolCall{read, search}}}}
				p := &retrievalProgress{started: time.Now(), phase: retrievalPhaseRetrieve}
				if mode == "held_denial" {
					p.accessDenied = access.ErrForbidden
				}
				turn := &turnExecution{parent: root, state: state, retrieval: p}
				ctx := context.WithValue(root, turnExecutionKey{}, turn)
				_, window := e.ordinaryAnswerContext(ctx, root, p, "s", "m")
				if window != nil {
					defer window.Close()
				}
				if mode == "mixed_page" || mode == "focused_read" || mode == "directory_next_page" {
					require.NotNil(t, window, "a returned page is eligible only for provisional same-stream body")
				} else {
					require.Nil(t, window, "uncertain results cannot acquire this additional answer window")
				}
				require.False(t, p.completeSearchEvidence)
				require.False(t, completedRetrievalRequests(state))
			})
		})
	}
}

func runOrdinaryProofWindow(t *testing.T, mode string) {
	t.Helper()
	root, scope, _, members, _, _, _, _ := answerRefsScopedFixture(t)
	parent, cancel := context.WithCancel(root)
	defer cancel()
	start := time.Now()
	if mode == "parent_deadline" {
		var stop context.CancelFunc
		parent, stop = context.WithDeadline(parent, start.Add(185*time.Second))
		defer stop()
	}
	m := &ordinaryProofChat{mockChat: &mockChat{}, mode: mode, start: start, closed: map[int]time.Time{}}
	e, _ := retrievalEngineWithModels(t, m)
	e.now = time.Now
	e.config.ParallelToolCalls = false
	e.retrievalBudgets = retrievalBudgets{
		retrieve: 180 * time.Second, synthesis: 60 * time.Second,
		overall: 240 * time.Second,
	}
	e.toolRegistry = agenttools.NewToolRegistry()
	completed := 0
	finish := func(int) {
		completed++
		if completed%2 == 0 && completed/2 <= len(ordinaryProofRoundEnds) {
			time.Sleep(max(time.Duration(0), time.Until(start.Add(ordinaryProofRoundEnds[completed/2-1]))))
		}
	}
	search := newResultSequenceTool(agenttools.ToolSearchKnowledge, func(call int) map[string]any {
		return map[string]any{
			"display_type": "search_results", "mode": "semantic", "count": 2,
			"knowledge_base_ids": []string{"kb-a", "kb-b"}, "results": []map[string]any{
				{
					"knowledge_id": "doc-a", "knowledge_base_id": "kb-a", "chunk_id": "chunk-a",
					"chunk_type": "text", "content": fmt.Sprintf("Verified A, search %d", call),
				},
				{
					"knowledge_id": "doc-b", "knowledge_base_id": "kb-b", "chunk_id": "chunk-b",
					"chunk_type": "text", "content": fmt.Sprintf("Verified B, search %d", call),
				},
			},
		}
	})
	search.onCall = finish
	read := &ordinaryProofRead{resultSequenceTool: newResultSequenceTool(agenttools.ToolReadDocument,
		func(call int) map[string]any {
			data := map[string]any{
				"display_type": "knowledge_chunks_list", "knowledge_id": "doc-a",
				"offset": call, "page": call + 1, "page_size": 1, "total_chunks": 2, "fetched_chunks": 1,
				"document": map[string]any{"knowledge_id": "doc-a", "chunk_count": 2},
				"chunks": []map[string]any{{
					"chunk_id": "chunk-a", "knowledge_id": "doc-a",
					"knowledge_base": "kb-a", "chunk_type": "text", "content": fmt.Sprintf("Required page %d", call),
				}},
			}
			if call == 0 {
				data["next_offset"] = 1 // The actual readPage continuation field, not invented full credit.
			}
			return data
		})}
	read.onCall = finish
	e.toolRegistry.RegisterTool(search)
	e.toolRegistry.RegisterTool(read)
	steer := &ordinaryWindowSteer{started: start, at: 1000 * time.Second}
	if mode == "pending_steer" {
		steer.at = 180500 * time.Millisecond
	}
	e.SetSteerSink(steer)
	if mode == "parent_cancel" {
		go func() { time.Sleep(175 * time.Second); cancel() }()
	}
	var body strings.Builder
	byID := map[string]string{}
	done, references, proofRefreshes, uncertainWrites := 0, 0, 0, 0
	var firstID, doneID string
	var slowStarted, slowEnded time.Time
	var slowContextDeadline time.Time
	var slowErr error
	var publishedIDs []string
	gate := func(ctx context.Context, content string, appendFrame func() error) error {
		work, stop := event.PublicationContext(ctx, parent)
		defer stop()
		for {
			if err := event.PreparePublication(work); err != nil {
				return err
			}
			if mode == "initial_denial" {
				return access.ErrForbidden
			}
			if strings.Contains(content, ordinaryProofNextBody) && slowStarted.IsZero() {
				slowStarted = time.Now()
				slowContextDeadline, _ = work.Deadline()
				select {
				case <-time.After(time.Until(start.Add(181327 * time.Millisecond))):
				case <-work.Done():
					slowErr = work.Err()
					return slowErr
				}
				slowEnded = time.Now()
				if mode == "revoked" || mode == "mixed_denial" {
					delete(members, 2) // Revoke an uncited workspace before the real live scope validation.
				}
			}
			if err := scope.ValidateOutput(work); err != nil {
				if mode == "mixed_denial" {
					return errors.Join(err, context.DeadlineExceeded)
				}
				return err
			}
			err := event.CommitPublication(work, appendFrame)
			if event.NeedsFreshPublicationProof(work, err) {
				proofRefreshes++ // Only an unsubmitted exact-fresh signal repeats snapshot AND live proof.
				continue
			}
			return err
		}
	}
	e.eventBus.On(event.EventAgentFinalAnswer, func(ctx context.Context, evt event.Event) error {
		data := evt.Data.(event.AgentFinalAnswerData)
		return gate(ctx, data.Content, func() error {
			if mode == "unknown_write" && strings.Contains(data.Content, ordinaryProofNextBody) {
				uncertainWrites++
				return errors.New("synthetic append result unknown")
			}
			body.WriteString(data.Content)
			byID[evt.ID] += data.Content
			if data.Done {
				done++
				doneID = evt.ID
			} else if data.Content != "" {
				publishedIDs = append(publishedIDs, evt.ID)
				if firstID == "" {
					firstID = evt.ID
				}
			}
			return nil
		})
	})
	e.eventBus.On(event.EventAgentReferences, func(ctx context.Context, _ event.Event) error {
		return gate(ctx, "", func() error { references++; return nil })
	})
	state, err := e.executeLoop(parent, &types.AgentState{},
		"Explain returned passages only; disclose unread pages. Execute any required next-page tool before answering.",
		emptyMessages(), nil, "s", "m")
	for _, finished := range m.done {
		<-finished
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	require.Equal(t, 13, search.count())
	require.Len(t, state.RoundSteps[4].ToolCalls, 2)
	require.Equal(t, agenttools.ToolReadDocument, state.RoundSteps[4].ToolCalls[0].Name)
	require.False(t, completeSearchBatch(state.RoundSteps[4].ToolCalls), "the mixed page is not complete search")
	require.False(t, completedRetrievalRequests(state), "an observed page must never buy forced synthesis")
	require.Equal(t, start.Add(161795*time.Millisecond), m.starts[7])
	require.Contains(t, m.requests[7], "Required page 0")
	require.Zero(t, m.forced, "no second generation may replace a continuing or rejected stream")
	positive := mode == "continue" || mode == "required_page"
	if positive {
		require.NoError(t, err)
		require.True(t, state.IsComplete)
		require.Equal(t, 1, done)
		require.Equal(t, 1, references)
		require.Equal(t, state.FinalAnswer, byID[doneID])
		require.Contains(t, state.FinalAnswer, "Unread pages are not covered")
		require.Contains(t, state.FinalAnswer, ordinaryProofNextBody)
		require.True(t, slowStarted.Before(start.Add(180*time.Second)))
		require.Equal(t, start.Add(181327*time.Millisecond), slowEnded)
		require.Equal(t, start.Add(240*time.Second), slowContextDeadline)
		require.NoError(t, slowErr)
		require.Equal(t, 1, proofRefreshes, "cross-cutoff live validation must refresh its pre-write snapshot")
		require.Equal(t, publishedIDs[len(publishedIDs)-1], doneID)
		require.Equal(t, start.Add(200*time.Second), m.closed[m.calls])
	} else {
		require.Error(t, err)
		require.False(t, state.IsComplete)
		require.Empty(t, state.FinalAnswer)
		require.Empty(t, state.KnowledgeRefs)
		require.Zero(t, done)
		require.Zero(t, references)
	}
	if mode == "required_page" {
		require.Equal(t, 9, m.calls)
		require.Equal(t, []int{0, 1}, read.offsets)
		require.Contains(t, m.requests[8], "Required page 1")
		require.False(t, read.deadlines[1].After(start.Add(180*time.Second)))
	} else {
		require.Equal(t, 8, m.calls)
		require.Equal(t, []int{0}, read.offsets)
		if positive {
			require.Equal(t, firstID, doneID)
		}
	}
	if mode == "revoked" || mode == "mixed_denial" || mode == "initial_denial" {
		require.ErrorIs(t, err, access.ErrForbidden)
	}
	if mode == "unknown_write" {
		require.Equal(t, 1, uncertainWrites, "an append with unknown outcome must never be replayed")
	}
	limits := map[string]time.Duration{
		"idle_limit": 231077 * time.Millisecond, "overall_limit": 240 * time.Second,
		"parent_cancel": 175 * time.Second, "parent_deadline": 185 * time.Second,
	}
	if limit, ok := limits[mode]; ok {
		require.Equal(t, start.Add(limit), m.closed[8])
	}
	t.Logf("synthetic same-stream proof gate; real Session seal/database persistence not exercised; body=%d",
		body.Len())
}
