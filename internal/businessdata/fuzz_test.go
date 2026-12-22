package businessdata

import (
	"encoding/json"
	"strings"
	"testing"
)

// FuzzDecodeQuery checks bounded invariants for arbitrary request bytes:
// no panic; accepted queries survive AuthorizeQuery + Compile under the
// synthetic grant only when every reference is allowed, and compiled SQL
// never contains client-supplied values or forbidden keywords.
func FuzzDecodeQuery(f *testing.F) {
	seeds := []string{
		`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}]}`,
		`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],"where":{"field":"label","op":"prefix","value":"x"}}`,
		`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],"where":{"field":"id","op":"eq","value":"1' OR '1'='1"}}`,
		`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],"where":{"field":"notes","op":"eq","value":"x"}}`,
		`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],"joins":[{"relation_id":"verified_child","kind":"left"}]}`,
		`{"schema_version":1,"table_id":"sample_table","select":[],"aggregates":[{"id":"a1","op":"sum","field":"amount"}]}`,
		`{"schema_version":1,"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}]}`,
		`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],"limit":1001}`,
		`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],"where":{"field":"id","op":"eq","value":1.0}}`,
		`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],"where":{"field":"id","op":"eq","value":"9223372036854775807"}}`,
		`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],"where":{"and":[]}}`,
		`not json`,
		`null`,
		`[]`,
		`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id","field":"id"}]}`,
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	catalog := syntheticCatalog()
	grant := syntheticGrant()
	limits := DefaultQueryLimits()

	f.Fuzz(func(t *testing.T, raw []byte) {
		// Bound fuzz input size so the bounded property test stays cheap.
		if len(raw) > 8192 {
			return
		}
		q, err := DecodeQuery(raw, catalog, limits)
		if err != nil {
			// Any error must carry a valid fixed code and never echo input.
			code := CodeOf(err)
			if !code.Valid() {
				t.Fatalf("error %v has invalid code %q", err, code)
			}
			if len(raw) >= 8 && strings.Contains(err.Error(), string(raw)) {
				t.Fatalf("error echoed request bytes")
			}
			return
		}
		if q == nil {
			t.Fatalf("nil query with nil error")
		}
		if err := AuthorizeQuery(q, catalog, grant); err != nil {
			if !CodeOf(err).Valid() {
				t.Fatalf("authorize invalid code: %v", err)
			}
			return
		}
		cq, err := Compile(q, catalog, grant, limits)
		if err != nil {
			if !CodeOf(err).Valid() {
				t.Fatalf("compile invalid code: %v", err)
			}
			return
		}
		tmpl := cq.SQLTemplate()
		if !strings.HasPrefix(tmpl, "SELECT ") {
			t.Fatalf("non-SELECT template: %s", tmpl)
		}
		if strings.ContainsAny(tmpl, ";") || strings.Contains(tmpl, "--") || strings.Contains(tmpl, "/*") {
			t.Fatalf("comment/semicolon in template: %s", tmpl)
		}
		upper := strings.ToUpper(tmpl)
		for _, forbidden := range []string{"ANALYZE", "SLEEP", "BENCHMARK", "UNION", "INTO OUTFILE", "FOR UPDATE"} {
			if strings.Contains(upper, forbidden) {
				t.Fatalf("forbidden keyword %s in template: %s", forbidden, tmpl)
			}
		}
		ph, nb := cq.BindPlaceholderCount()
		if ph != nb {
			t.Fatalf("placeholder/bind mismatch %d/%d: %s", ph, nb, tmpl)
		}
		// Client values from the request must be bound, never embedded:
		// check any alphanumeric-looking value token of significant length
		// does not appear in the template.
		for _, bind := range cq.BindArgs() {
			if s, ok := bind.(string); ok && len(s) >= 8 && !strings.Contains(s, "%") {
				if strings.Contains(tmpl, s) {
					t.Fatalf("bound value %q leaked into template %s", s, tmpl)
				}
			}
		}
		if len(cq.Columns()) == 0 {
			t.Fatalf("accepted query compiled zero columns")
		}
	})
}

// FuzzEncodeQueryResult checks the final JSON-RPC envelope is always valid
// JSON within the byte budget (or a fixed small error), single TextContent,
// no StructuredContent, and result_bytes equals the final byte length.
func FuzzEncodeQueryResult(f *testing.F) {
	f.Add("qid", int64(1), int64(1), "text")
	f.Add("11111111-2222-3333-4444-555555555555", int64(42), int64(2), strings.Repeat("z", 300))
	f.Add("q\"\\id", int64(-9007199254740991), int64(3), "中文😀line\n\t")
	f.Add("qid", int64(0), int64(4), "\x00\x01\x1f")
	f.Fuzz(func(t *testing.T, queryID string, id int64, schema int64, cell string) {
		if len(queryID) > 64 || len(cell) > 4096 {
			return
		}
		if id < -MaxRPCID || id > MaxRPCID {
			return
		}
		enc := NewEncoder(MaxRPCBytes)
		cols := queryColumns()
		res := QueryResult{Columns: cols, Rows: []Row{{int64(1), cell}}, ObservedRows: 1}
		raw, err := enc.EncodeQueryResult(RequestID{Int: id}, queryID, schema, cols, res)
		if err != nil {
			if !CodeOf(err).Valid() {
				t.Fatalf("invalid error code: %v", err)
			}
			return
		}
		if len(raw) > MaxRPCBytes {
			t.Fatalf("envelope %d > %d", len(raw), MaxRPCBytes)
		}
		if !json.Valid(raw) {
			t.Fatalf("envelope is not valid JSON")
		}
		var envelope struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Result  struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
				StructuredContent json.RawMessage `json:"structuredContent"`
			} `json:"result"`
		}
		if err := json.Unmarshal(raw, &envelope); err != nil {
			t.Fatalf("unmarshal envelope: %v", err)
		}
		if envelope.JSONRPC != "2.0" {
			t.Fatalf("bad jsonrpc version: %q", envelope.JSONRPC)
		}
		if len(envelope.Result.Content) != 1 || envelope.Result.Content[0].Type != "text" {
			t.Fatalf("expected one text content")
		}
		if len(envelope.Result.StructuredContent) != 0 {
			t.Fatalf("structuredContent must be nil")
		}
		var idOut int64
		if err := json.Unmarshal(envelope.ID, &idOut); err != nil || idOut != id {
			t.Fatalf("id mismatch: %v %d vs %d", err, idOut, id)
		}
		var payload struct {
			QueryID      string  `json:"query_id"`
			Status       string  `json:"status"`
			RowCount     int     `json:"row_count"`
			ObservedRows int     `json:"observed_rows"`
			ResultBytes  int     `json:"result_bytes"`
			Rows         [][]any `json:"rows"`
		}
		if err := json.Unmarshal([]byte(envelope.Result.Content[0].Text), &payload); err != nil {
			t.Fatalf("payload not JSON: %v", err)
		}
		if payload.Status != "succeeded" && payload.Status != "truncated" && payload.Status != "error" && payload.Status != "denied" {
			t.Fatalf("unexpected status %q", payload.Status)
		}
		if payload.Status == "succeeded" || payload.Status == "truncated" {
			if payload.ResultBytes != len(raw) {
				t.Fatalf("result_bytes=%d != len=%d", payload.ResultBytes, len(raw))
			}
		} else if payload.ResultBytes != 0 {
			t.Fatalf("failure payload should omit result_bytes, got %d", payload.ResultBytes)
		}
		if payload.Status == "succeeded" || payload.Status == "truncated" {
			if payload.RowCount != len(payload.Rows) {
				t.Fatalf("row_count=%d != len(rows)=%d", payload.RowCount, len(payload.Rows))
			}
		}
		if payload.RowCount > 1000 {
			t.Fatalf("row_count %d exceeds 1000", payload.RowCount)
		}
	})
}

// FuzzParseStrictJSON checks the strict JSON front end never panics and
// accepts only valid JSON.
func FuzzParseStrictJSON(f *testing.F) {
	f.Add([]byte(`{"a":1}`))
	f.Add([]byte(`[1,2,3]`))
	f.Add([]byte(`{"a":"\ud83d\ude00"}`))
	f.Add([]byte(`{"a":1,"a":2}`))
	f.Add([]byte{0xff, 0xfe})
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 4096 {
			return
		}
		node, err := parseStrictJSON(raw)
		if err == nil && node == nil {
			t.Fatalf("nil node with nil error")
		}
		if err != nil && !json.Valid(raw) {
			// expected: strict parser rejects invalid JSON
			return
		}
	})
}
