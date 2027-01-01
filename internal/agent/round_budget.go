package agent

import (
	"fmt"
	"strings"
	"time"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/types"
)

var errRetrievalRoundBudget = fmt.Errorf("ordinary retrieval round cannot fit before its deadline: %w",
	errIncompleteAgentTurn)

// retrievalRoundBudget is a per-turn scheduling estimate, never source proof or
// task-completion credit. Original deadlines still bound every actual call.
type retrievalRoundBudget struct {
	longest time.Duration
	epoch   uint64
}

func (b *retrievalRoundBudget) reset() {
	b.longest = 0
	b.epoch++
}

func (b *retrievalRoundBudget) observe(elapsed time.Duration) {
	b.longest = max(b.longest, elapsed)
}

// budgetNextRetrievalRound leaves the complete-search reserve policy intact.
// Without that credit, a slow ordinary call must leave room for the existing
// required-work decision, whose call and selected tools share half the remaining
// retrieval window. Reserving two observed round costs after the next ordinary
// round requires three costs now. This is admission, not a deadline extension.
func (e *AgentEngine) budgetNextRetrievalRound(state *types.AgentState, guards *loopGuards,
	now time.Time,
) (bool, error) {
	p, budget := &guards.retrieval, &guards.roundBudget
	if !p.active() || p.completeSearchEvidence || budget.longest <= 0 ||
		!p.overallDeadline().After(p.retrievalDeadline()) ||
		p.budgets.resolved().synthesis >= p.retrievalDeadline().Sub(p.started) ||
		!e.generationReserveAllowsTools() {
		return false, nil
	}
	if p.accessDenied != nil {
		return false, p.accessDenied
	}
	cost := max(budget.longest, p.budgets.resolved().synthesis/2)
	remaining := p.retrievalDeadline().Sub(now)
	if remaining <= 0 {
		return false, errRetrievalRoundBudget
	}
	if !completedRetrievalRequests(state) {
		// Missing/partial/failed work cannot buy a synthesis opportunity. Keep
		// the ordinary necessary followup while it fits, otherwise fail clearly
		// before opening another expensive request; never fall back over it.
		if remaining <= cost {
			return false, errRetrievalRoundBudget
		}
		return false, nil
	}
	if remaining/2 <= cost {
		// A late completed batch may leave too little even for the required
		// decision. Do not start a predictably starved decision or skip it.
		return false, errRetrievalRoundBudget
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
