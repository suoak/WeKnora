//go:build portal_parallelism_operator && linux

package router

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

type controlledParallelismCoverage struct {
	Searched        int `json:"searched"`
	Failed          int `json:"failed"`
	Skipped         int `json:"unsearchable"`
	Planned         int `json:"planned"`
	Completed       int `json:"completed"`
	Partial         int `json:"partial"`
	TimedOut        int `json:"timed_out"`
	BudgetExhausted int `json:"budget_exhausted"`
}

type controlledParallelismSummary struct {
	Parsed, ToolError, RPCError bool
	Status                      string
	Returned                    int
	Coverage                    controlledParallelismCoverage
	IdentitySHA256              string
}

func controlledBatchParallelismResponseSummary(response []byte) controlledParallelismSummary {
	summary := controlledParallelismSummary{Status: "unknown"}
	var envelope struct {
		Error  json.RawMessage
		Result struct {
			IsError bool
			Content []struct{ Text string }
		}
	}
	if json.Unmarshal(response, &envelope) != nil {
		return summary
	}
	summary.Parsed, summary.ToolError = true, envelope.Result.IsError
	summary.RPCError = len(envelope.Error) > 0 && string(envelope.Error) != "null"
	if len(envelope.Result.Content) != 1 {
		return summary
	}
	var body struct {
		Status  string `json:"status"`
		Results []struct {
			Document string `json:"knowledge_id"`
			Chunk    string `json:"chunk_id"`
		} `json:"results"`
		Searched        int `json:"searched_kbs"`
		Failed          int `json:"failed_kbs"`
		Skipped         int `json:"unsearchable_kbs"`
		Planned         int `json:"planned_kbs"`
		Completed       int `json:"completed_kbs"`
		Partial         int `json:"partial_kbs"`
		TimedOut        int `json:"timed_out_kbs"`
		BudgetExhausted int `json:"budget_exhausted_kbs"`
	}
	if json.Unmarshal([]byte(envelope.Result.Content[0].Text), &body) != nil {
		return summary
	}
	switch body.Status {
	case "complete", "partial", "failed", "no_scope", "no_searchable_index":
		summary.Status = body.Status
	}
	summary.Returned = len(body.Results)
	summary.Coverage = controlledParallelismCoverage{
		Searched: body.Searched, Failed: body.Failed, Skipped: body.Skipped,
		Planned: body.Planned, Completed: body.Completed, Partial: body.Partial,
		TimedOut: body.TimedOut, BudgetExhausted: body.BudgetExhausted,
	}
	// Tuple framing, field order and result order are deterministic. These bytes
	// never leave this function: only their digest is included in the safe row.
	identities, _ := json.Marshal(body.Results)
	digest := sha256.Sum256(identities)
	summary.IdentitySHA256 = fmt.Sprintf("%x", digest)
	return summary
}

func TestControlledParallelismSummaryRetainsCoverageAndHashesOnly(t *testing.T) {
	makeResponse := func(first, second, status string) []byte {
		body := map[string]any{
			"status": status, "searched_kbs": 71, "partial_kbs": 23,
			"results": []any{
				map[string]any{"knowledge_id": first, "chunk_id": "chunk-a", "content": "private-body"},
				map[string]any{"knowledge_id": second, "chunk_id": "chunk-b", "title": "private-title"},
			},
		}
		text, _ := json.Marshal(body)
		raw, _ := json.Marshal(map[string]any{"result": map[string]any{
			"content": []any{map[string]any{"text": string(text)}},
		}})
		return raw
	}
	a := controlledBatchParallelismResponseSummary(makeResponse("doc-a", "doc-b", "partial"))
	b := controlledBatchParallelismResponseSummary(makeResponse("doc-b", "doc-a", "partial"))
	if !a.Parsed || a.ToolError || a.RPCError || a.Returned != 2 || a.Status != "partial" ||
		a.Coverage.Searched != 71 || a.Coverage.Partial != 23 || a.IdentitySHA256 == b.IdentitySHA256 {
		t.Fatal("coverage or ordered identity digest changed")
	}
	encoded, _ := json.Marshal(a)
	for _, sensitive := range []string{"doc-a", "doc-b", "chunk-a", "private-body", "private-title"} {
		if strings.Contains(string(encoded), sensitive) {
			t.Fatal("safe summary retained an original identity or content")
		}
	}
	unknown := controlledBatchParallelismResponseSummary(makeResponse("doc-a", "doc-b", "private-status"))
	if unknown.Status != "unknown" {
		t.Fatal("unknown status must not enter stdout")
	}
	if controlledBatchParallelismResponseSummary([]byte("malformed")).Parsed {
		t.Fatal("malformed envelope cannot be parsed")
	}
}
