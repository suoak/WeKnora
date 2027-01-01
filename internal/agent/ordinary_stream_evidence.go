package agent

import (
	"strings"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/types"
)

// ordinaryStreamEvidence recognizes returned passages, never complete search,
// complete documents, task readiness, or source authorization. A readPage result
// may legitimately have next_offset, and a list may have next_page. Those fields
// remain visible to the same tool-capable provider: requesting another tool still
// withdraws its answer candidate and retains the original retrieval deadline.
// Failed/degraded/omitted results cannot acquire this additional window.
func ordinaryStreamEvidence(state *types.AgentState) bool {
	if state == nil {
		return false
	}
	body := false
	for _, step := range state.RoundSteps {
		for _, call := range step.ToolCalls {
			if !isRetrievalToolName(call.Name) || call.Target != nil || call.Result == nil ||
				!call.Result.Success || call.Result.Error != "" || call.Result.Data == nil {
				return false
			}
			data := call.Result.Data
			for _, key := range []string{"partial_failures", "omitted_for_budget", "mode_fallbacks"} {
				if _, exists := data[key]; exists {
					return false
				}
			}
			for _, key := range []string{
				"incomplete", "truncated", "rerank_degraded", "coverage_incomplete", "coverage_timeout",
				"access_denied", "acl_denied",
			} {
				if value, exists := data[key]; exists && value != false {
					return false
				}
			}
			if value, exists := data["rerank_outcome"]; exists && value != string(types.RerankOutcomeOK) {
				return false
			}
			if requested, exists := data["requested_mode"]; exists {
				mode, ok := requested.(string)
				if !ok || mode == "" || mode != retrievalString(data, "mode") {
					return false
				}
			}
			if call.Name == agenttools.ToolListDocuments {
				continue // Directory metadata alone never qualifies a body stream.
			}
			callBody := false
			for _, field := range []string{"results", "chunks", "chunk_results"} {
				for _, row := range retrievalRows(data[field]) {
					chunkID, _ := requiredReadChunkIdentity(row)
					kb, alias := retrievalString(row, "knowledge_base_id"), retrievalString(row, "knowledge_base")
					if kb != "" && alias != "" && kb != alias {
						return false
					}
					kb = firstNonEmptyString(kb, alias, retrievalString(data, "knowledge_base_id"))
					knowledge := retrievalString(row, "knowledge_id")
					if chunkID == "" || kb == "" || knowledge == "" ||
						strings.ContainsRune(kb, '\x00') || strings.ContainsRune(knowledge, '\x00') ||
						strings.TrimSpace(retrievalString(row, "content")) == "" {
						return false
					}
					callBody = true
				}
			}
			if !callBody {
				return false
			}
			body = true
		}
	}
	return body
}
