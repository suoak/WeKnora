//go:build portal_final_auth_operator

package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/gin-gonic/gin"
)

func listKBFinalAuthFixtureResponse(text string, toolError bool) []byte {
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"isError": toolError, "content": []map[string]string{{"type": "text", "text": text}}}})
	return raw
}

func TestListKBFinalAuthSummaryTruth(t *testing.T) {
	expected := []string{"synthetic-a", "synthetic-b"}
	cases := []struct {
		name                       string
		body                       []byte
		scope                      string
		received, toolError, known bool
	}{
		{"MATCH", listKBFinalAuthFixtureResponse(`[{"id":"synthetic-b"},{"id":"synthetic-a"}]`, false), "MATCH", true, false, true},
		{"MISMATCH", listKBFinalAuthFixtureResponse(`[{"id":"synthetic-a"}]`, false), "MISMATCH", true, false, true},
		{"TOOL_ERROR", listKBFinalAuthFixtureResponse("denied", true), "UNKNOWN", true, true, false},
		{"RPC_ERROR", []byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32603}}`), "UNKNOWN", false, false, false},
		{"MALFORMED", []byte(`{`), "UNKNOWN", false, false, false},
		{"DUPLICATE", listKBFinalAuthFixtureResponse(`[{"id":"synthetic-a"},{"id":"synthetic-a"}]`, false), "MISMATCH", true, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := listKBFinalAuthSummarize(http.StatusOK, tc.body, expected)
			if s.ActualScopeEquality != tc.scope || s.ToolResultReceived != tc.received || s.ToolError != tc.toolError || s.ActualCountKnown != tc.known {
				t.Fatal("unsafe scope/result classification")
			}
		})
	}
	if expected[0] != "synthetic-a" {
		t.Fatal("expected scope mutated")
	}
}

func TestListKBFinalAuthSingleDispatchAndContextLoss(t *testing.T) {
	for _, drop := range []bool{false, true} {
		name := "OBSERVED"
		if drop {
			name = "UNKNOWN"
		}
		t.Run(name, func(t *testing.T) {
			engine := gin.New()
			engine.ContextWithFallback = true
			engine.Use(legacyReadScopeMiddleware(nil))
			calls := 0
			engine.POST("/api/v1/mcp/personal", func(c *gin.Context) {
				calls++
				if drop {
					c.Request = c.Request.WithContext(context.Background())
				}
				raw, _ := io.ReadAll(c.Request.Body)
				var envelope struct {
					Method string `json:"method"`
					Params struct {
						Name      string         `json:"name"`
						Arguments map[string]any `json:"arguments"`
					} `json:"params"`
				}
				if json.Unmarshal(raw, &envelope) != nil || envelope.Method != "tools/call" || envelope.Params.Name != "list_knowledge_bases" || len(envelope.Params.Arguments) != 0 {
					t.Fatal("single normal list request changed")
				}
				var target *access.PortalKBTarget
				if target.Revalidate(c) != access.ErrForbidden {
					t.Fatal("original target result changed")
				}
				c.Data(http.StatusOK, "application/json", listKBFinalAuthFixtureResponse("synthetic denial", true))
			})
			request := listKBFinalAuthRequest(context.Background(), "synthetic-only")
			if request.URL.Path != "/api/v1/mcp/personal" || request.Header.Get("Authorization") != "Bearer synthetic-only" || request.Header.Get("X-Tenant-ID") != "" || request.Header.Get("MCP-Protocol-Version") != "2024-11-05" {
				t.Fatal("normal auth route or scope modified")
			}
			status, body, sink := listKBFinalAuthDispatch(engine, request)
			state, safe := listKBFinalAuthObserver(sink.Snapshot())
			summary := listKBFinalAuthSummarize(status, body, nil)
			if calls != 1 || state != name || !summary.ToolResultReceived || !summary.ToolError || summary.ActualScopeEquality != "UNKNOWN" {
				t.Fatal("error observation lost or scope invented")
			}
			wantStatus := "OBSERVED_ERROR"
			if drop {
				wantStatus = "UNKNOWN"
			}
			if listKBFinalAuthCaptureStatus(summary, state, true) != wantStatus {
				t.Fatal("error/unknown capture mislabeled success")
			}
			if !drop && safe["TARGET_UNAVAILABLE.FORBIDDEN"] != 1 {
				t.Fatal("original failure counters omitted")
			}
		})
	}
}

func TestListKBFinalAuthClosedLabelsAndTermination(t *testing.T) {
	state, clean := listKBFinalAuthObserver(map[string]uint64{"TARGET_ENTER.NONE": 1, "arbitrary-sensitive-label": 1})
	if state != "UNKNOWN" || len(clean) != 1 {
		t.Fatal("dynamic labels exported or observation overstated")
	}
	for mask := 0; mask < 32; mask++ {
		if listKBFinalAuthOwnHoldReady(mask&1 != 0, mask&2 != 0, mask&4 != 0, mask&8 != 0, mask&16 != 0) != (mask == 31) {
			t.Fatal("own hold release allowed before all terminal conditions")
		}
	}
	s := listKBFinalAuthSummary{ToolResultReceived: true, ToolError: true, ActualScopeEquality: "UNKNOWN"}
	if listKBFinalAuthCaptureStatus(s, "OBSERVED", false) != "INCOMPLETE" {
		t.Fatal("work drain ignored")
	}
	s.ToolResultReceived = false
	if listKBFinalAuthCaptureStatus(s, "OBSERVED", true) != "INCOMPLETE" {
		t.Fatal("missing tool result treated as complete")
	}
}

func TestListKBFinalAuthProtectedInput(t *testing.T) {
	input := listKBFinalAuthInput{DSN: "postgres://synthetic.invalid", Key: "synthetic-only", YAML: "synthetic", RuntimeSHA: listKBFinalAuthBase, CompiledBaselineSHA: listKBFinalAuthBase, PriorNormalScopeReceiptSHA: strings.Repeat("0", 64), RuntimeAcceptanceReceiptSHA: strings.Repeat("1", 64)}
	for i := 0; i < 71; i++ {
		input.ExpectedKBs = append(input.ExpectedKBs, fmt.Sprintf("synthetic-%d", i))
	}
	raw, _ := json.Marshal(input)
	if _, err := listKBFinalAuthDecode(bytes.NewReader(raw)); err != nil {
		t.Fatal("valid protected input rejected")
	}
	for _, field := range []string{"Question", "Gold", "Tool", "Args", "Isolated", "Retry", "Parallelism", "ScalarTransport", "SetProof"} {
		t.Run(field, func(t *testing.T) {
			bad := append(append([]byte(nil), raw[:len(raw)-1]...), []byte(`,"`+field+`":true}`)...)
			if _, err := listKBFinalAuthDecode(bytes.NewReader(bad)); err == nil {
				t.Fatal("public-like selector accepted")
			}
		})
	}
	for _, bad := range [][]byte{append(append([]byte(nil), raw...), []byte(` {}`)...), bytes.Repeat([]byte{' '}, listKBFinalAuthInputLimit+1)} {
		if _, err := listKBFinalAuthDecode(bytes.NewReader(bad)); err == nil {
			t.Fatal("oversized or multiple inputs accepted")
		}
	}
	input.ExpectedKBs[70] = input.ExpectedKBs[0]
	raw, _ = json.Marshal(input)
	if _, err := listKBFinalAuthDecode(bytes.NewReader(raw)); err == nil {
		t.Fatal("duplicate expected scope accepted")
	}
}

func TestListKBFinalAuthResponseIDBinding(t *testing.T) {
	request := listKBFinalAuthRequest(context.Background(), "synthetic-only")
	if request.Header.Get("MCP-Protocol-Version") != "2024-11-05" {
		t.Fatal("normal protocol version changed")
	}
	cases := []struct {
		name string
		id   json.RawMessage
	}{{"NULL", json.RawMessage(`null`)}, {"OTHER_NUMBER", json.RawMessage(`2`)}, {"STRING", json.RawMessage(`"1"`)}, {"MISSING", nil}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var envelope map[string]json.RawMessage
			if json.Unmarshal(listKBFinalAuthFixtureResponse(`[{"id":"synthetic"}]`, false), &envelope) != nil {
				t.Fatal("synthetic response unavailable")
			}
			if tc.id == nil {
				delete(envelope, "id")
			} else {
				envelope["id"] = tc.id
			}
			raw, _ := json.Marshal(envelope)
			s := listKBFinalAuthSummarize(http.StatusOK, raw, []string{"synthetic"})
			if s.ToolResultReceived || s.ActualScopeEquality != "UNKNOWN" || s.ActualCountKnown {
				t.Fatal("uncorrelated response treated as original tool result")
			}
		})
	}
}
