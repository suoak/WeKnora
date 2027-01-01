package agent

import (
	"fmt"
	"strings"
	"time"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/types"
)

var errRetrievalRoundBudget = fmt.Errorf("retrieval deadline reached before the ordinary round: %w",
	errIncompleteAgentTurn)

// retrievalRoundBudget is a per-turn scheduling estimate, never source proof or
// task-completion credit. Original deadlines still bound every actual call.
type retrievalRoundBudget struct {
	longest  time.Duration
	previous time.Duration
	growth   time.Duration
	samples  int
	epoch    uint64
}

// New steering invalidates the prior decision, not the turn's authority or deadlines.
func (g *loopGuards) resetGenerationDecision() {
	g.retrieval.reserveFollowupDone = false
	g.retrieval.reserveDecisionDone = false
	g.retrieval.decisionDeadline = time.Time{}
	g.retrieval.completeSearchEvidence = false
	g.roundBudget = retrievalRoundBudget{epoch: g.roundBudget.epoch + 1}
}

func (b *retrievalRoundBudget) observe(elapsed time.Duration) {
	if elapsed <= 0 {
		return
	}
	if b.samples > 0 {
		b.growth = max(b.growth, elapsed-b.previous)
	}
	b.longest = max(b.longest, elapsed)
	b.previous = elapsed
	b.samples = min(b.samples+1, 2)
}

// budgetNextRetrievalRound can admit the existing required-work decision before
// the fixed reserve. Its call and selected tools share half the remaining
// retrieval window. Leaving two round costs after another ordinary round needs
// three costs now. Complete-search runs also account for observed cost growth:
// waiting for the fixed reserve can strand required work in a very short slice.
// This estimates scheduling cost, never task completion or source authority.
func (e *AgentEngine) budgetNextRetrievalRound(state *types.AgentState, guards *loopGuards,
	now time.Time,
) (bool, error) {
	p, budget := &guards.retrieval, &guards.roundBudget
	if !p.active() || budget.longest <= 0 ||
		!p.overallDeadline().After(p.retrievalDeadline()) ||
		p.budgets.resolved().synthesis >= p.retrievalDeadline().Sub(p.started) ||
		!e.generationReserveAllowsTools() {
		return false, nil
	}
	if p.accessDenied != nil {
		return false, p.accessDenied
	}
	cost := max(budget.longest, p.budgets.resolved().synthesis/2)
	if p.completeSearchEvidence {
		// Two completed rounds distinguish a cost trend from startup latency.
		// Search-only surfaces retain their existing direct-generation reserve.
		if budget.samples < 2 || !e.generationReserveHasFollowupTools() {
			return false, nil
		}
		cost = max(cost, budget.longest+budget.growth)
	}
	remaining := p.retrievalDeadline().Sub(now)
	if remaining <= 0 {
		// Setup can cross the cutoff after loop admission. Complete searches
		// retain the loop's bounded synthesis path without a new decision.
		if p.completeSearchEvidence {
			return false, nil
		}
		return false, errRetrievalRoundBudget
	}
	// A slow previous call cannot prove that a shorter ordinary reply or a
	// necessary page fetch will miss its deadline. Keep the original path
	// unless there is room for the decision and a complete request history.
	if remaining/2 <= cost || !completedRetrievalRequests(state) {
		return false, nil
	}
	return remaining/3 <= cost, nil
}

// completedRetrievalRequests checks requested calls, not whether the task or
// every document is complete. Mixed batches never gain completeSearchEvidence.
// Only the existing bounded decision may establish that no required tool work
// remains; selected followups still have to execute and validate normally.
func completedRetrievalRequests(state *types.AgentState) bool {
	if state == nil {
		return false
	}
	hasBody := false
	for _, step := range state.RoundSteps {
		for _, call := range step.ToolCalls {
			switch call.Name {
			case agenttools.ToolSearchKnowledge, agenttools.ToolReadDocument, agenttools.ToolListDocuments:
			default:
				return false
			}
			if call.Target != nil || call.Result == nil || call.Result.Error != "" ||
				!completeGenerationFollowup(call) {
				return false
			}
			if call.Name == agenttools.ToolReadDocument && !completeRoundBudgetRead(call) {
				return false
			}
			for _, key := range []string{
				"coverage_incomplete", "coverage_timeout", "access_denied", "acl_denied",
				"rerank_degraded", "mode_fallbacks",
			} {
				if value, exists := call.Result.Data[key]; exists && value != false {
					return false
				}
			}
			hasBody = hasBody || call.Name != agenttools.ToolListDocuments
		}
	}
	return hasBody
}

// This only recognizes a whole returned read for scheduling. It is not source
// authorization, and neither creates nor repairs complete-search credit.
func completeRoundBudgetRead(call types.ToolCall) bool {
	if call.Target != nil || call.Result == nil || !completeGenerationFollowup(call) || call.Result.Error != "" {
		return false
	}
	data := call.Result.Data
	for _, key := range []string{"mode_fallbacks", "requested_mode", "partial_failures", "omitted_for_budget"} {
		if _, exists := data[key]; exists {
			return false
		}
	}
	for _, key := range []string{
		"rerank_degraded", "coverage_incomplete", "coverage_timeout", "access_denied", "acl_denied",
	} {
		if value, exists := data[key]; exists && value != false {
			return false
		}
	}
	if value, exists := data["rerank_outcome"]; exists && value != string(types.RerankOutcomeOK) {
		return false
	}
	id := retrievalString(call.Args, "id")
	rows := retrievalRows(data["chunks"])
	document := retrievalMapValue(data["document"])
	pageSize, knownPageSize := retrievalCount(data["page_size"])
	if id == "" || strings.ContainsRune(id, '\x00') || retrievalString(data, "knowledge_id") != id ||
		retrievalString(document, "knowledge_id") != id ||
		retrievalString(data, "display_type") != "knowledge_chunks_list" || len(rows) == 0 ||
		!knownPageSize || pageSize < len(rows) ||
		!retrievalCountMatches(data["page"], 1) || !retrievalCountMatches(data["offset"], 0) ||
		!retrievalCountMatches(data["total_chunks"], len(rows)) ||
		!retrievalCountMatches(data["fetched_chunks"], len(rows)) ||
		!retrievalCountMatches(document["chunk_count"], len(rows)) {
		return false
	}
	for _, key := range []string{"focus_chunk_id", "single_chunk", "faq_id", "faq_question", "match_count"} {
		if _, exists := data[key]; exists {
			return false
		}
	}
	if value, exists := call.Args["regex"]; exists && value != false {
		return false
	}
	for _, params := range []map[string]any{call.Args, data} {
		if value, exists := params["query"]; exists && value != "" {
			return false
		}
		for _, key := range []string{"offset", "context"} {
			if value, exists := params[key]; exists && !retrievalCountMatches(value, 0) {
				return false
			}
		}
	}
	chunks := make(map[string]bool, len(rows))
	kbID := ""
	for _, row := range rows {
		chunkID, _ := requiredReadChunkIdentity(row)
		rowKB, aliasKB := retrievalString(row, "knowledge_base_id"), retrievalString(row, "knowledge_base")
		if rowKB != "" && aliasKB != "" && rowKB != aliasKB {
			return false
		}
		rowKB = firstNonEmptyString(rowKB, aliasKB)
		if chunkID == "" || chunks[chunkID] || rowKB == "" || strings.ContainsRune(rowKB, '\x00') ||
			(kbID != "" && rowKB != kbID) ||
			retrievalString(row, "knowledge_id") != id || strings.TrimSpace(retrievalString(row, "content")) == "" {
			return false
		}
		if value, exists := row["role"]; exists && value != "" {
			return false
		}
		if _, exists := row["match_snippet"]; exists {
			return false
		}
		kbID, chunks[chunkID] = rowKB, true
	}
	for _, metadata := range []map[string]any{data, document} {
		for _, key := range []string{"knowledge_base_id", "knowledge_base"} {
			if value, exists := metadata[key]; exists && value != kbID {
				return false
			}
		}
	}
	return true
}
