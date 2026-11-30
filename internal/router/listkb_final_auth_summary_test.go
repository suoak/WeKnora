//go:build portal_final_auth_operator

package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"

	"github.com/Tencent/WeKnora/internal/application/access"
)

const (
	listKBFinalAuthBase       = "de5c031724e0b8679d28dd0af5993a30e8b2e900"
	listKBFinalAuthInputLimit = 4 << 20
)

type listKBFinalAuthInput struct {
	DSN, Key, YAML, RuntimeSHA, CompiledBaselineSHA         string
	PriorNormalScopeReceiptSHA, RuntimeAcceptanceReceiptSHA string
	Env                                                     map[string]string
	ExpectedKBs                                             []string
}

func listKBFinalAuthDecode(reader io.Reader) (listKBFinalAuthInput, error) {
	var input listKBFinalAuthInput
	raw, err := io.ReadAll(io.LimitReader(reader, listKBFinalAuthInputLimit+1))
	if err != nil || len(raw) > listKBFinalAuthInputLimit {
		return input, errors.New("invalid protected input")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil {
		return input, errors.New("invalid protected input")
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF || input.DSN == "" || input.Key == "" || input.YAML == "" ||
		input.RuntimeSHA != listKBFinalAuthBase || input.CompiledBaselineSHA != listKBFinalAuthBase ||
		len(input.ExpectedKBs) != 71 || !listKBFinalAuthHash(input.PriorNormalScopeReceiptSHA) ||
		!listKBFinalAuthHash(input.RuntimeAcceptanceReceiptSHA) {
		return input, errors.New("invalid protected input")
	}
	seen := map[string]bool{}
	for _, id := range input.ExpectedKBs {
		if id == "" || seen[id] {
			return input, errors.New("invalid protected input")
		}
		seen[id] = true
	}
	return input, nil
}

func listKBFinalAuthHash(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, c := range value {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

type listKBFinalAuthSummary struct {
	Parsed              bool   `json:"rpc_parsed"`
	RPCError            bool   `json:"rpc_error"`
	ToolResultReceived  bool   `json:"tool_result_received"`
	ToolError           bool   `json:"tool_error"`
	ActualScopeEquality string `json:"actual_scope_equality"`
	ActualCountKnown    bool   `json:"actual_count_known"`
	ActualCount         int    `json:"actual_count"`
}

func listKBFinalAuthSummarize(status int, body []byte, expected []string) listKBFinalAuthSummary {
	s := listKBFinalAuthSummary{ActualScopeEquality: "UNKNOWN"}
	var rpc struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  json.RawMessage `json:"result"`
		Error   json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &rpc) != nil || rpc.JSONRPC != "2.0" || !bytes.Equal(bytes.TrimSpace(rpc.ID), []byte("1")) {
		return s
	}
	s.Parsed = true
	if len(rpc.Error) > 0 && string(rpc.Error) != "null" {
		s.RPCError = true
		return s
	}
	var result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if len(rpc.Result) == 0 || json.Unmarshal(rpc.Result, &result) != nil || result.Content == nil {
		return s
	}
	s.ToolResultReceived = true
	s.ToolError = result.IsError
	if status != http.StatusOK || s.ToolError || len(result.Content) != 1 || result.Content[0].Type != "text" {
		return s
	}
	var rows []struct {
		ID string `json:"id"`
	}
	if json.Unmarshal([]byte(result.Content[0].Text), &rows) != nil || rows == nil {
		return s
	}
	ids := make([]string, len(rows))
	seen := map[string]bool{}
	for i, row := range rows {
		if row.ID == "" || seen[row.ID] {
			s.ActualScopeEquality = "MISMATCH"
			return s
		}
		ids[i] = row.ID
		seen[row.ID] = true
	}
	s.ActualCountKnown = true
	s.ActualCount = len(ids)
	s.ActualScopeEquality = "MISMATCH"
	wanted := append([]string(nil), expected...)
	slices.Sort(wanted)
	slices.Sort(ids)
	if slices.Equal(ids, wanted) {
		s.ActualScopeEquality = "MATCH"
	}
	return s
}

func listKBFinalAuthDispatch(handler http.Handler, request *http.Request) (int, []byte, *access.Phase3FinalAuthDiagnostics) {
	observed, sink := access.WithPhase3FinalAuthDiagnostics(request.Context())
	reply := httptest.NewRecorder()
	handler.ServeHTTP(reply, request.WithContext(observed))
	return reply.Code, append([]byte(nil), reply.Body.Bytes()...), sink
}

func listKBFinalAuthObserver(counts map[string]uint64) (string, map[string]uint64) {
	// Exact SID closed stage/cause schema; invalid labels never leave the row.
	stages := strings.Fields("TARGET_ENTER PUBLIC_ENTER TARGET_UNAVAILABLE TARGET_CONTEXT_DENIED TARGET_EMPLOYEE_ERROR TARGET_EMPLOYEE_DENIED TARGET_PUBLIC_RETURN_ERROR TARGET_PUBLIC_BASE_READ_ERROR TARGET_PUBLIC_BASE_SEARCH_ERROR TARGET_PRIVATE_LOAD_ERROR TARGET_PRIVATE_SNAPSHOT_DIFFERENCE TARGET_PRIVATE_CREDENTIAL_ERROR TARGET_PRIVATE_CONTEXT_ERROR TARGET_PRIVATE_BASE_READ_ERROR TARGET_PRIVATE_BASE_SEARCH_ERROR TARGET_GRANT_SET_INVALID TARGET_DOCUMENT_CONTEXT_ERROR TARGET_DOCUMENT_GRANT_ERROR PUBLIC_GRANT_NIL PUBLIC_FRESH_AUTHORIZE_ERROR PUBLIC_GRANT_IDENTITY_DIFFERENCE PUBLIC_SNAPSHOT_DIFFERENCE DIFF_SNAPSHOT_NIL DIFF_SUBJECT DIFF_CREDENTIAL DIFF_TENANT_PORTAL DIFF_KB_ANCHOR DIFF_SPACE_POLICY_AUTHORITY DIFF_SPACE_POLICY_ANNOTATION DIFF_KB_POLICY_AUTHORITY DIFF_KB_POLICY_ANNOTATION DIFF_DOCUMENT_IDENTITIES DIFF_DOCUMENT_READ_STATE DIFF_DOCUMENT_CURRENT_VERSION DIFF_DOCUMENT_POLICY_AUTHORITY DIFF_DOCUMENT_POLICY_ANNOTATION")
	causes := strings.Fields("NONE FORBIDDEN UNAUTHORIZED OWNERSHIP_FORBIDDEN NOT_FOUND LEGACY_SOURCE_RESTRICTED CONTEXT_DEADLINE CONTEXT_CANCELED DATABASE_SQLSTATE OPAQUE_UNTYPED")
	allowed := map[string]bool{}
	for _, stage := range stages {
		for _, cause := range causes {
			allowed[stage+"."+cause] = true
		}
	}
	clean := map[string]uint64{}
	valid := true
	for key, value := range counts {
		if !allowed[key] {
			valid = false
			continue
		}
		clean[key] = value
	}
	if valid && (clean["TARGET_ENTER.NONE"] > 0 || clean["PUBLIC_ENTER.NONE"] > 0) {
		return "OBSERVED", clean
	}
	return "UNKNOWN", clean
}

func listKBFinalAuthCaptureStatus(s listKBFinalAuthSummary, observer string, drained bool) string {
	if !drained || !s.ToolResultReceived {
		return "INCOMPLETE"
	}
	if observer != "OBSERVED" {
		return "UNKNOWN"
	}
	if s.ToolError || s.RPCError {
		return "OBSERVED_ERROR"
	}
	if s.ActualScopeEquality == "MISMATCH" {
		return "SCOPE_MISMATCH"
	}
	if s.ActualScopeEquality != "MATCH" {
		return "UNKNOWN"
	}
	return "OBSERVED_SUCCESS"
}

// Parent controller must also see process termination; this helper is not a
// hold operation and cannot release any lease from the operator process.
func listKBFinalAuthOwnHoldReady(result, handler, workers, driver, process bool) bool {
	return result && handler && workers && driver && process
}

// Use the original request context. No identity, scope or grant is constructed.
func listKBFinalAuthRequest(ctx context.Context, key string) *http.Request {
	raw := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_knowledge_bases","arguments":{}}}`)
	request := httptest.NewRequest(http.MethodPost, "/api/v1/mcp/personal", bytes.NewReader(raw)).WithContext(ctx)
	request.Header.Set("Authorization", "Bearer "+key)
	request.Header.Set("MCP-Protocol-Version", "2024-11-05")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	return request
}
