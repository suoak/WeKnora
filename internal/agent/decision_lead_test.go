package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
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

type decisionLeadRound struct {
	think, first, second, end time.Duration
}

// Only timing comes from the sanitized QA722 clock. Payloads and the required
// followup below are synthetic: those logs do not establish either one. The
// post-tool subscriber accounts for the rest of each observed round/gap. The
// first Act, not the first model request, starts the retrieval clock.
var decisionLeadQA722 = []decisionLeadRound{
	{1306, 6480, 10518, 13699},
	{17850, 22820, 30048, 34711},
	{41171, 50401, 53681, 58648},
	{65021, 73275, 79723, 86610},
	{95019, 104488, 111837, 119815},
	{128745, 139173, 146171, 154505},
}

const decisionLeadBody = "Verified required result. Complete."

type decisionLeadChat struct {
	*mockChat
	start                                 time.Time
	rounds                                []decisionLeadRound
	mode                                  string
	ordinary, decisions, final            int
	starts                                []time.Time
	decisionAt, decisionEnd               time.Time
	finalAt, finalEnd                     time.Time
	retrievalStart, retrievalEnd, overall time.Time
	credit                                bool
	finalMessages                         []chat.Message
	finalOptions                          chat.ChatOptions
	beforeFinal                           func()
}

func decisionLeadWait(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	select {
	case <-time.After(delay):
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *decisionLeadChat) ChatStream(ctx context.Context, messages []chat.Message,
	opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	reply := func(response mockResponse) (<-chan types.StreamResponse, error) {
		return (&mockChat{responses: []mockResponse{response}}).ChatStream(ctx, messages, opts)
	}
	if opts.ToolChoice == "none" {
		m.final++
		m.finalAt, m.finalMessages, m.finalOptions = time.Now(), append([]chat.Message(nil), messages...), *opts
		m.finalEnd, _ = ctx.Deadline()
		if m.beforeFinal != nil {
			m.beforeFinal()
		}
		if err := decisionLeadWait(ctx, 55*time.Second); err != nil {
			return nil, err
		}
		// A visible non-Done increment must pass the independent live gate
		// before finalize.go commits completion. Done-only is not that check.
		return reply(mockResponse{chunks: []types.StreamResponse{
			{ResponseType: types.ResponseTypeAnswer, Content: "Verified required result. "},
			{ResponseType: types.ResponseTypeAnswer, Content: "Complete.", Done: true, FinishReason: "stop"},
		}})
	}
	if decisionLeadRequest(messages) {
		m.decisions++
		m.decisionAt, m.decisionEnd = time.Now(), time.Time{}
		m.decisionEnd, _ = ctx.Deadline()
		p := executionFromContext(ctx).retrieval
		m.credit = p.completeSearchEvidence
		m.retrievalStart, m.retrievalEnd, m.overall = p.started, p.retrievalDeadline(), p.overallDeadline()
		switch m.mode {
		case "decision_error":
			return nil, errors.New("synthetic necessary-work decision failed")
		case "decision_denied":
			return nil, errors.Join(access.ErrForbidden, context.DeadlineExceeded)
		case "decision_timeout":
			<-ctx.Done()
			return nil, ctx.Err()
		case "ignore_parent":
			time.Sleep(60 * time.Second) // Deliberately ignore the actual child AND parent cancellation.
			synctest.Wait()              // Settle the parent timer before checking its error.
			return nil, context.DeadlineExceeded
		}
		if err := decisionLeadWait(ctx, 7697*time.Millisecond); err != nil {
			return nil, err
		}
		return reply(retrievalToolResponse("necessary-search", agenttools.ToolSearchKnowledge,
			`{"query":"required independent verification"}`))
	}
	m.ordinary++
	m.starts = append(m.starts, time.Now())
	if m.ordinary > len(m.rounds) {
		if m.mode == "anomaly_required" && m.ordinary == len(m.rounds)+2 {
			return reply(plainAnswerResponse(decisionLeadBody))
		}
		if m.mode == "history_partial" {
			return nil, access.ErrForbidden // Required work still has to run; no cached-body fallback.
		}
		if err := decisionLeadWait(ctx, 7697*time.Millisecond); err != nil {
			return nil, err
		}
		return reply(retrievalToolResponse("ordinary-necessary-search", agenttools.ToolSearchKnowledge,
			`{"query":"required independent verification"}`))
	}
	round := m.rounds[m.ordinary-1]
	if err := decisionLeadWait(ctx, time.Until(m.start.Add(round.think*time.Millisecond))); err != nil {
		return nil, err
	}
	response := retrievalToolResponse(fmt.Sprintf("lead-%d-a", m.ordinary), agenttools.ToolSearchKnowledge,
		fmt.Sprintf(`{"query":"new-source-%d-a"}`, m.ordinary))
	second := retrievalToolResponse(fmt.Sprintf("lead-%d-b", m.ordinary), agenttools.ToolSearchKnowledge,
		fmt.Sprintf(`{"query":"new-source-%d-b"}`, m.ordinary))
	response.chunks[0].ToolCalls = append(response.chunks[0].ToolCalls, second.chunks[0].ToolCalls...)
	return reply(response)
}

type decisionLeadResult struct {
	model                      *decisionLeadChat
	state                      *types.AgentState
	err                        error
	successes, toolProofs      int
	publicationProofs, rejects int
	done, complete             int
	body                       string
	requiredAt, requiredEnd    time.Time
	requiredDeadline           time.Time
	toolErr                    error
}

func runDecisionLead(t *testing.T, mode string, constant bool, parentLimit time.Duration) decisionLeadResult {
	t.Helper()
	root, scope, _, members, _, _, _, _ := answerRefsScopedFixture(t)
	parent, cancel := context.WithTimeout(root, parentLimit)
	defer cancel()
	m := &decisionLeadChat{mockChat: &mockChat{}, start: time.Now(), rounds: decisionLeadQA722, mode: mode}
	if constant {
		m.rounds = nil
		for i := time.Duration(0); i < 6; i++ {
			base := i * 35000
			m.rounds = append(m.rounds, decisionLeadRound{base + 1306, base + 16000, base + 25000, base + 35000})
		}
	}
	if mode == "anomaly_required" || mode == "ignore_parent" {
		end := time.Duration(130000)
		if mode == "ignore_parent" {
			end = 140000
		}
		m.rounds = []decisionLeadRound{
			{1306, 16000, 25000, 35000},
			{36306, 51000, 60000, 70000},
			{71306, 100000, 120000, end},
		}
	}
	e := newTestEngine(t, m, withMaxIterations(20))
	e.now = time.Now // Budget arithmetic AND actual context timers share the synctest clock.
	e.config.ParallelToolCalls = false
	result := decisionLeadResult{model: m}
	var toolCtx context.Context
	search := newResultSequenceTool(agenttools.ToolSearchKnowledge, func(call int) map[string]any {
		return map[string]any{"results": []map[string]any{{
			"knowledge_base_id": "kb-a", "knowledge_id": "doc-a", "chunk_id": fmt.Sprint("source-", call),
			"chunk_type": types.ChunkTypeText, "content": fmt.Sprint("Verified source body ", call),
		}}}
	})
	search.observeContext = func(ctx context.Context) { toolCtx = ctx }
	search.result = func(call int) (*types.ToolResult, error) {
		result.toolProofs++
		if err := scope.ValidateOutput(toolCtx); err != nil {
			return nil, err
		}
		necessary := m.decisions > 0 || m.ordinary > len(m.rounds)
		var err error
		if necessary {
			result.requiredAt, result.requiredDeadline = time.Now(), time.Time{}
			result.requiredDeadline, _ = toolCtx.Deadline()
			duration := 10 * time.Second
			if constant {
				duration = 29 * time.Second
			}
			err = decisionLeadWait(toolCtx, duration)
			result.requiredEnd, result.toolErr = time.Now(), err
		} else {
			round := m.rounds[m.ordinary-1]
			target := round.first
			if call%2 == 1 {
				target = round.second
			}
			err = decisionLeadWait(toolCtx, time.Until(m.start.Add(target*time.Millisecond)))
		}
		if err != nil {
			return nil, err
		}
		if necessary && mode == "required_failed" {
			return &types.ToolResult{Success: false, Error: "necessary verification failed"}, nil
		}
		if necessary && mode == "required_revoked" {
			delete(members, 2) // An uncited workspace is still part of the live scope.
		}
		if err := scope.ValidateOutput(toolCtx); err != nil {
			return nil, err
		}
		data := search.dataFor(call)
		if (necessary && mode == "required_partial") || (call == 0 && mode == "history_partial") {
			data["has_more"] = true
		}
		return &types.ToolResult{Success: true, Output: fmt.Sprint("live verification ", call), Data: data}, nil
	}
	registerGenerationDefaultTools(e, search)
	e.eventBus.On(event.EventAgentToolResult, func(ctx context.Context, evt event.Event) error {
		data := evt.Data.(event.AgentToolResultData)
		if data.Success {
			result.successes++
		}
		if m.decisions == 0 && m.ordinary <= len(m.rounds) && strings.HasSuffix(data.ToolCallID, "-b") {
			// Synchronous result/round bookkeeping is part of observed round
			// cost, not a fictitious additional provider request or tool result.
			round := m.rounds[m.ordinary-1]
			return decisionLeadWait(ctx, time.Until(m.start.Add(round.end*time.Millisecond)))
		}
		return nil
	})
	if mode == "publication_revoked" {
		m.beforeFinal = func() { delete(members, 2) }
	}
	e.eventBus.On(event.EventAgentFinalAnswer, func(ctx context.Context, evt event.Event) error {
		data := evt.Data.(event.AgentFinalAnswerData)
		work, stop := event.PublicationContext(ctx, parent)
		defer stop()
		if err := event.PreparePublication(work); err != nil {
			return err
		}
		result.publicationProofs++
		if err := scope.ValidateOutput(work); err != nil {
			result.rejects++
			return err
		}
		if mode == "publication_denied" && !data.Done && data.Content != "" {
			result.rejects++
			return access.ErrForbidden
		}
		return event.CommitPublication(work, func() error {
			result.body += data.Content
			if data.Done {
				result.done++
			}
			return nil
		})
	})
	e.eventBus.On(event.EventAgentComplete, func(context.Context, event.Event) error {
		result.complete++
		return nil
	})
	result.state, result.err = e.executeLoop(parent, &types.AgentState{}, "verify any necessary sources and summarize",
		emptyMessages(), nil, "s", "m")
	return result
}

func TestDecisionLeadQA722PreservesRequiredWorkAndGeneration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runDecisionLead(t, "success", false, 300*time.Second)
		m := r.model
		t.Logf("ordinary=%d decisions=%d successes=%d decision_at=%s decision_end=%s tool_at=%s tool_end=%s err=%v",
			m.ordinary, m.decisions, r.successes, m.decisionAt.Sub(m.start), m.decisionEnd.Sub(m.start),
			r.requiredAt.Sub(m.start), r.requiredEnd.Sub(m.start), r.err)
		require.NoError(t, r.err)
		require.Equal(t, 4, m.ordinary)
		require.Equal(t, []time.Time{
			m.start, m.start.Add(13699 * time.Millisecond), m.start.Add(34711 * time.Millisecond),
			m.start.Add(58648 * time.Millisecond),
		}, m.starts)
		require.Equal(t, 1, m.decisions)
		require.True(t, m.credit, "lead time must not manufacture or clear existing complete-search credit")
		require.Equal(t, m.start.Add(1306*time.Millisecond), m.retrievalStart)
		require.Equal(t, m.retrievalStart.Add(180*time.Second), m.retrievalEnd)
		require.Equal(t, m.retrievalStart.Add(240*time.Second), m.overall)
		// Round costs end at the next request: 13.699, 21.012, 23.937,
		// 27.962 seconds. One-step growth is max(7.313, 2.925, 4.025).
		// At 58.648: remaining/3 > 31.250. At 86.610: remaining/3
		// <= 35.275 < remaining/2. These independent values admit the
		// original necessary-work decision while it can still do real work.
		require.Equal(t, m.start.Add(86610*time.Millisecond), m.decisionAt)
		require.Equal(t, m.start.Add(133958*time.Millisecond), m.decisionEnd)
		require.Equal(t, m.start.Add(94307*time.Millisecond), r.requiredAt)
		require.Equal(t, m.start.Add(104307*time.Millisecond), r.requiredEnd)
		require.Equal(t, m.decisionEnd, r.requiredDeadline)
		require.NoError(t, r.toolErr)
		require.Equal(t, 9, r.successes, "eight completed searches plus the actually selected necessary search")
		require.Equal(t, 9, r.toolProofs)
		require.Equal(t, 1, m.final)
		require.Equal(t, r.requiredEnd, m.finalAt)
		require.Equal(t, m.start.Add(164307*time.Millisecond), m.finalEnd)
		require.False(t, m.finalEnd.After(m.overall))
		require.Equal(t, "none", m.finalOptions.ToolChoice)
		require.Empty(t, m.finalOptions.Tools)
		replies := 0
		for _, message := range m.finalMessages {
			if message.Role == "tool" {
				replies++
				require.NotEmpty(t, message.ToolCallID)
			}
		}
		require.Equal(t, 9, replies, "the independent generation must use the actual live paired transcript")
		require.True(t, r.state.IsComplete)
		require.Equal(t, decisionLeadBody, r.state.FinalAnswer)
		require.Equal(t, decisionLeadBody, r.body)
		require.Positive(t, r.publicationProofs, "new scheduling never replaces independent live publication proof")
		require.Zero(t, r.rejects)
		require.Equal(t, 1, r.done)
		require.Equal(t, 1, r.complete)
	})
}

func TestDecisionLeadRequiredWorkFailuresNeverUseCachedBodies(t *testing.T) {
	for _, mode := range []string{
		"decision_error", "decision_denied", "decision_timeout", "required_failed", "required_partial",
		"required_revoked", "publication_denied", "publication_revoked",
	} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := runDecisionLead(t, mode, false, 300*time.Second)
				require.Error(t, r.err)
				require.Equal(t, 4, r.model.ordinary)
				require.Equal(t, 1, r.model.decisions)
				require.False(t, r.state.IsComplete)
				require.Empty(t, r.state.FinalAnswer)
				require.Empty(t, r.body)
				require.Zero(t, r.done)
				require.Equal(t, 1, r.complete)
				require.NotNil(t, r.state.LifecycleFailure)
				if strings.HasPrefix(mode, "publication_") {
					require.Equal(t, 9, r.successes)
					require.Equal(t, 1, r.model.final)
					require.Equal(t, 1, r.rejects, "refusal must actually reach the pre-commit live callback")
				} else {
					require.Zero(t, r.model.final,
						"no generation or retry may erase a failed decision or necessary tool")
				}
				if strings.Contains(mode, "revoked") || strings.Contains(mode, "denied") {
					require.ErrorIs(t, r.err, access.ErrForbidden)
				}
			})
		})
	}
}

func TestDecisionLeadKeepsIncompleteHistoryAndShortParent(t *testing.T) {
	t.Run("deadline_during_round_setup", func(t *testing.T) {
		e := newTestEngine(t, &decisionLeadChat{})
		registerGenerationDefaultTools(e, newResultSequenceTool(agenttools.ToolSearchKnowledge, nil))
		g := &loopGuards{}
		g.retrieval.started = time.Now()
		g.roundBudget.observe(70 * time.Second)
		g.roundBudget.observe(70 * time.Second)
		for _, delay := range []time.Duration{0, time.Millisecond} {
			now := g.retrieval.retrievalDeadline().Add(delay)
			g.retrieval.completeSearchEvidence = true
			require.False(t, g.retrieval.reserveGeneration(now))
			decision, err := e.budgetNextRetrievalRound(nil, g, now)
			require.NoError(t, err, "leave expiration to the existing loop handling")
			require.False(t, decision)
			g.retrieval.completeSearchEvidence = false
			decision, err = e.budgetNextRetrievalRound(nil, g, now)
			require.ErrorIs(t, err, errRetrievalRoundBudget)
			require.False(t, decision)
			g.retrieval.completeSearchEvidence = true
			g.retrieval.accessDenied = access.ErrForbidden
			_, err = e.budgetNextRetrievalRound(nil, g, now)
			require.ErrorIs(t, err, access.ErrForbidden)
			g.retrieval.accessDenied = nil
		}
	})
	for _, mode := range []string{"history_partial", "parent_short"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				limit := 300 * time.Second
				if mode == "parent_short" {
					limit = 170 * time.Second
				}
				r := runDecisionLead(t, mode, false, limit)
				require.Error(t, r.err)
				require.Zero(t, r.model.decisions, "no complete credit or no distinct generation window")
				require.Equal(t, 7, r.model.ordinary)
				require.Zero(t, r.model.final)
				require.False(t, r.state.IsComplete)
				require.Empty(t, r.state.FinalAnswer)
				require.Zero(t, r.done)
				if mode == "history_partial" {
					require.ErrorIs(t, r.err, access.ErrForbidden)
				} else {
					require.ErrorIs(t, r.err, context.DeadlineExceeded)
					require.Equal(t, r.model.start.Add(limit), r.requiredDeadline)
					require.Equal(t, r.requiredDeadline, r.requiredEnd)
				}
			})
		})
	}
}

func TestDecisionLeadFinalGenerationStillHitsParentCeiling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runDecisionLead(t, "success", true, 200*time.Second)
		require.NoError(t, r.err)
		require.Equal(t, 3, r.model.ordinary)
		require.Equal(t, 1, r.model.decisions)
		require.Equal(t, 7, r.successes)
		require.Equal(t, r.model.start.Add(105*time.Second), r.model.decisionAt)
		require.Equal(t, r.model.start.Add(143153*time.Millisecond), r.model.decisionEnd)
		require.Equal(t, r.model.start.Add(141697*time.Millisecond), r.model.finalAt)
		require.True(t, r.model.finalAt.Add(60*time.Second).After(r.model.start.Add(200*time.Second)))
		require.Equal(t, r.model.start.Add(200*time.Second), r.model.finalEnd)
		require.Equal(t, 1, r.model.final)
		require.True(t, r.state.IsComplete)
		require.Equal(t, decisionLeadBody, r.state.FinalAnswer)
		require.Equal(t, decisionLeadBody, r.body)
		require.Equal(t, 1, r.done)
	})
}

func TestDecisionLeadOutlierStillRunsNecessaryOrdinaryWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runDecisionLead(t, "anomaly_required", false, 300*time.Second)
		require.NoError(t, r.err)
		// The third cost jumps from 35s to 60s. Its conservative forecast
		// cannot fit two costs now; that uncertainty cannot refuse the task.
		require.Zero(t, r.model.decisions)
		require.Zero(t, r.model.final)
		require.Equal(t, 5, r.model.ordinary)
		require.Equal(t, 7, r.successes)
		require.Equal(t, r.model.start.Add(137697*time.Millisecond), r.requiredAt)
		require.Equal(t, r.model.start.Add(147697*time.Millisecond), r.requiredEnd)
		require.NoError(t, r.toolErr)
		require.True(t, r.state.IsComplete)
		require.Equal(t, decisionLeadBody, r.state.FinalAnswer)
		require.Equal(t, decisionLeadBody, r.body)
		require.Equal(t, 1, r.done)
	})
}

func TestDecisionLeadIgnoringDecisionStillHitsRealParent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runDecisionLead(t, "ignore_parent", false, 200*time.Second)
		require.ErrorIs(t, r.err, context.DeadlineExceeded)
		require.Equal(t, 3, r.model.ordinary)
		require.Equal(t, 1, r.model.decisions)
		require.Equal(t, r.model.start.Add(140*time.Second), r.model.decisionAt)
		require.Equal(t, r.model.start.Add(160653*time.Millisecond), r.model.decisionEnd)
		require.Equal(t, r.model.start.Add(200*time.Second), time.Now())
		require.False(t, time.Now().Before(r.model.decisionEnd), "the provider actually ignored its child deadline")
		require.Zero(t, r.model.final)
		require.Empty(t, r.body)
		require.Zero(t, r.done)
		require.False(t, r.state.IsComplete)
		require.Empty(t, r.state.FinalAnswer)
		require.Equal(t, "parent", r.state.LifecycleFailure.DeadlineOrigin)
	})
}

// Match only the current request's exact control prompt. A live transcript
// containing an earlier prompt must not misclassify an ordinary model call.
func decisionLeadRequest(messages []chat.Message) bool {
	return len(messages) > 0 && messages[len(messages)-1].Role == "user" &&
		messages[len(messages)-1].Content == generationDecisionPrompt
}

type decisionLeadStallChat struct {
	*reserveRegressionChat
	ignore                       bool
	decisions                    int
	decisionAt, decisionDeadline time.Time
}

func (m *decisionLeadStallChat) ChatStream(ctx context.Context, messages []chat.Message,
	opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	if !decisionLeadRequest(messages) {
		return m.reserveRegressionChat.ChatStream(ctx, messages, opts)
	}
	m.decisions++
	m.decisionAt, m.decisionDeadline = m.clock.Now(), time.Time{}
	m.decisionDeadline, _ = ctx.Deadline()
	if m.ignore {
		m.clock.Advance(60 * time.Second)
	} else {
		m.clock.Advance(m.decisionDeadline.Sub(m.clock.Now()))
	}
	return nil, context.DeadlineExceeded
}

func TestDecisionLeadControlPromptIsCurrentRequestOnly(t *testing.T) {
	for _, messages := range [][]chat.Message{
		nil,
		{{Role: "user", Content: generationDecisionPrompt}, {Role: "user", Content: "new required work"}},
		{{Role: "system", Content: generationDecisionPrompt}},
		{{Role: "user", Content: generationDecisionPrompt + " "}},
	} {
		require.False(t, decisionLeadRequest(messages))
	}
	require.True(t, decisionLeadRequest([]chat.Message{{Role: "user", Content: generationDecisionPrompt}}))
}
