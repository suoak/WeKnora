package businessdata

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		IsError           bool            `json:"isError"`
	} `json:"result"`
}

func decodeEnvelope(t *testing.T, raw []byte) (rpcEnvelope, map[string]any) {
	t.Helper()
	if len(raw) > MaxRPCBytes {
		t.Fatalf("final RPC %d bytes exceeds %d", len(raw), MaxRPCBytes)
	}
	if !json.Valid(raw) {
		t.Fatalf("final RPC is not valid JSON")
	}
	var env rpcEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	if env.JSONRPC != "2.0" {
		t.Fatalf("jsonrpc = %q", env.JSONRPC)
	}
	if len(env.Result.Content) != 1 || env.Result.Content[0].Type != "text" {
		t.Fatalf("expected exactly one TextContent, got %+v", env.Result.Content)
	}
	if len(env.Result.StructuredContent) != 0 {
		t.Fatalf("structuredContent must be nil/absent, got %s", env.Result.StructuredContent)
	}
	var payload map[string]any
	dec := json.NewDecoder(strings.NewReader(env.Result.Content[0].Text))
	dec.UseNumber()
	if err := dec.Decode(&payload); err != nil {
		t.Fatalf("text payload is not valid JSON: %v", err)
	}
	return env, payload
}

func queryColumns() []CompiledColumn {
	return []CompiledColumn{
		{FieldID: "id", Type: TypeBigInt, Encoding: EncodingString, Nullable: false},
		{FieldID: "label", Type: TypeVarchar, Encoding: EncodingString, Nullable: false},
	}
}

func TestRequestIDBoundaries(t *testing.T) {
	okIDs := []string{
		`1`, `0`, `-1`, `9007199254740991`, `-9007199254740991`, `"abc"`,
		`"` + strings.Repeat("a", 128) + `"`,
		`"` + strings.Repeat("界", 42) + `aa"`, // 42*3+2 = 128 bytes exactly
	}
	for _, raw := range okIDs {
		if _, err := ParseRequestID(json.RawMessage(raw)); err != nil {
			t.Errorf("valid id rejected: %s (%v)", raw, err)
		}
	}
	badIDs := []string{
		``, `null`, `true`, `false`, `1.5`, `1e2`, `9007199254740992`, `-9007199254740992`,
		`{}`, `[]`, `"` + strings.Repeat("a", 129) + `"`,
		`"` + strings.Repeat("界", 43) + `"`, // 129 bytes
		`"\ud800"`,
	}
	for _, raw := range badIDs {
		if _, err := ParseRequestID(json.RawMessage(raw)); err == nil {
			t.Errorf("invalid id accepted: %s", raw)
		}
	}
}

func TestEncodeQuerySuccessAndResultBytesSelfReference(t *testing.T) {
	enc := NewEncoder(MaxRPCBytes)
	id := RequestID{Int: 42}
	cols := queryColumns()
	rows := []Row{
		{"9007199254740993", "alpha"},
		{"-9223372036854775808", "中文😀"},
	}
	res := QueryResult{Columns: cols, Rows: rows, ObservedRows: 2}
	raw, err := enc.EncodeQueryResult(id, "11111111-2222-3333-4444-555555555555", 1, cols, res)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	env, payload := decodeEnvelope(t, raw)
	if string(env.ID) != "42" {
		t.Fatalf("id roundtrip: %s", env.ID)
	}
	if payload["status"] != "succeeded" || payload["truncated"] != false || payload["has_more"] != false {
		t.Fatalf("unexpected flags: %v", payload)
	}
	if payload["row_count"].(json.Number).String() != "2" || payload["observed_rows"].(json.Number).String() != "2" {
		t.Fatalf("unexpected counts: %v", payload)
	}
	if payload["truncation_reason"] != "none" {
		t.Fatalf("unexpected reason: %v", payload["truncation_reason"])
	}
	resultBytes := payload["result_bytes"].(json.Number).String()
	if resultBytes != strconvItoa(len(raw)) {
		t.Fatalf("result_bytes=%s does not equal final RPC length %d", resultBytes, len(raw))
	}
	// Bigint must remain a JSON string (never a JSON number).
	rowsOut := payload["rows"].([]any)
	first := rowsOut[0].([]any)
	if _, ok := first[0].(string); !ok || first[0] != "9007199254740993" {
		t.Fatalf("bigint output must be canonical string, got %#v", first[0])
	}
	// UTF-8 unicode preserved in text payload.
	if !strings.Contains(env.Result.Content[0].Text, "中文😀") {
		t.Fatalf("unicode payload lost")
	}
}

func strconvItoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestEncodeQuerySingleRowTooLargeReturnsZeroTruncated(t *testing.T) {
	enc := NewEncoder(MaxRPCBytes)
	cols := queryColumns()
	// One row whose escaped text alone exceeds 262144 bytes.
	huge := strings.Repeat("a", 300000)
	res := QueryResult{Columns: cols, Rows: []Row{{"1", huge}}, ObservedRows: 1}
	raw, err := enc.EncodeQueryResult(RequestID{Int: 1}, "qid", 1, cols, res)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	_, payload := decodeEnvelope(t, raw)
	if payload["status"] != "truncated" || payload["truncated"] != true {
		t.Fatalf("oversized row must be truncated: status=%v truncated=%v",
			payload["status"], payload["truncated"])
	}
	if payload["truncation_reason"] != "byte_limit" {
		t.Fatalf("expected byte_limit, got %v", payload["truncation_reason"])
	}
	if payload["row_count"].(json.Number).String() != "0" {
		t.Fatalf("expected 0 rows, got %v", payload["row_count"])
	}
	if payload["has_more"] != true {
		t.Fatalf("has_more must be true when rows were dropped")
	}
	if payload["observed_rows"].(json.Number).String() != "1" {
		t.Fatalf("observed_rows should reflect consumed scan rows: %v", payload["observed_rows"])
	}
	rowsOut, ok := payload["rows"].([]any)
	if !ok || len(rowsOut) != 0 {
		t.Fatalf("rows must be an empty array, got %#v", payload["rows"])
	}
	if strings.Contains(string(raw), "aaaaaa") {
		t.Fatalf("oversized row content leaked into output")
	}
	if payload["result_bytes"].(json.Number).String() != strconvItoa(len(raw)) {
		t.Fatalf("result_bytes mismatch")
	}
}

func TestEncodeQueryKeepsMaximumRowsUnderByteBudget(t *testing.T) {
	enc := NewEncoder(MaxRPCBytes)
	cols := queryColumns()
	// 1000 rows with 20-byte labels => 1000 rows fit comfortably? Estimate:
	// rows as JSON quoted ~ 40 bytes each -> 40KB total, yes fits. Verify
	// row_count is exact and no truncation.
	rows := make([]Row, 1000)
	for i := range rows {
		rows[i] = Row{int64(i + 1), "row-label"}
	}
	res := QueryResult{Columns: cols, Rows: rows, ObservedRows: 1001, HasMore: true}
	raw, err := enc.EncodeQueryResult(RequestID{Int: 1}, "qid", 1, cols, res)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	_, payload := decodeEnvelope(t, raw)
	if payload["status"] != "truncated" || payload["truncation_reason"] != "row_limit" {
		t.Fatalf("1001-row scan should be row_limit truncated: status=%v reason=%v",
			payload["status"], payload["truncation_reason"])
	}
	if payload["row_count"].(json.Number).String() != "1000" ||
		payload["observed_rows"].(json.Number).String() != "1001" {
		t.Fatalf("unexpected counts: %v / %v", payload["row_count"], payload["observed_rows"])
	}
	if payload["has_more"] != true || payload["truncated"] != true {
		t.Fatalf("unexpected flags: %v", payload)
	}
	if n := len(payload["rows"].([]any)); n != 1000 {
		t.Fatalf("expected 1000 rows, got %d", n)
	}

	// Exactly 1000 rows with no extra observed => succeeded, not truncated.
	res2 := QueryResult{Columns: cols, Rows: rows, ObservedRows: 1000, HasMore: false}
	raw2, err := enc.EncodeQueryResult(RequestID{Int: 1}, "qid", 1, cols, res2)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	_, payload2 := decodeEnvelope(t, raw2)
	if payload2["status"] != "succeeded" || payload2["truncated"] != false || payload2["has_more"] != false {
		t.Fatalf("1000 rows exact should succeed: %v", payload2)
	}

	// Byte-budget cuts rows: 1000 rows each with long labels overflow the
	// budget, encoder removes whole trailing rows only, no field truncation.
	longRows := make([]Row, 1000)
	for i := range longRows {
		longRows[i] = Row{int64(i + 1), strings.Repeat("x", 250)}
	}
	res3 := QueryResult{Columns: cols, Rows: longRows, ObservedRows: 1000}
	raw3, err := enc.EncodeQueryResult(RequestID{Int: 1}, "qid", 1, cols, res3)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	_, payload3 := decodeEnvelope(t, raw3)
	rc, _ := payload3["row_count"].(json.Number).Int64()
	if rc >= 1000 || rc <= 0 {
		t.Fatalf("expected partial row set after byte truncation, got %d", rc)
	}
	if payload3["status"] != "truncated" || payload3["truncation_reason"] != "byte_limit" ||
		payload3["has_more"] != true {
		t.Fatalf("unexpected truncation fields: %v", payload3)
	}
	outRows := payload3["rows"].([]any)
	for _, r := range outRows {
		cell := r.([]any)[1].(string)
		if len(cell) != 250 {
			t.Fatalf("row field was truncated: len=%d", len(cell))
		}
	}
}

func TestEncodeQueryFinalByteBudgetExactBoundary(t *testing.T) {
	// Use small synthetic budgets to exercise the exact final boundary
	// cheaply, plus the full 262144 boundary via 1000 rows.
	cols := queryColumns()
	rows := []Row{{"1", "alpha"}, {"2", "beta"}, {"3", "gamma"}}
	res := QueryResult{Columns: cols, Rows: rows, ObservedRows: 3}

	full, err := NewEncoder(MaxRPCBytes).EncodeQueryResult(RequestID{Int: 1}, "qid", 1, cols, res)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	// A budget of exactly len(full) keeps the same output.
	exact, err := NewEncoder(len(full)).EncodeQueryResult(RequestID{Int: 1}, "qid", 1, cols, res)
	if err != nil {
		t.Fatalf("exact budget: %v", err)
	}
	if len(exact) != len(full) {
		t.Fatalf("exact budget changed output: %d vs %d", len(exact), len(full))
	}
	// One byte less forces dropping a row; output must fit and be valid.
	smaller, err := NewEncoder(len(full)-1).EncodeQueryResult(RequestID{Int: 1}, "qid", 1, cols, res)
	if err != nil {
		t.Fatalf("smaller budget: %v", err)
	}
	if len(smaller) > len(full)-1 {
		t.Fatalf("output %d exceeds budget %d", len(smaller), len(full)-1)
	}
	_, payload := decodeEnvelope(t, smaller)
	if payload["row_count"].(json.Number).String() != "2" || payload["truncation_reason"] != "byte_limit" {
		t.Fatalf("expected 2 rows byte_limit, got %v", payload)
	}
}

func TestEncodeLargeIDAndEscapingBudget(t *testing.T) {
	// 128-byte string id containing quotes/backslashes/control chars is
	// counted by its escaped final bytes and still fits.
	idStr := `a"b\c` + strings.Repeat("z", 118) + "\n\t\x01" // 5+118+3 = 126 bytes
	if len(idStr) != 126 {
		// normalize to exactly 128 bytes using raw ASCII
		idStr = `a"b\c` + strings.Repeat("z", 120) + "\n\t\x01"
	}
	id := RequestID{IsString: true, Str: idStr}
	cols := queryColumns()
	res := QueryResult{Columns: cols, Rows: []Row{{"1", "ok"}}, ObservedRows: 1}
	raw, err := NewEncoder(MaxRPCBytes).EncodeQueryResult(id, "qid", 1, cols, res)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	env, payload := decodeEnvelope(t, raw)
	var gotID string
	if err := json.Unmarshal(env.ID, &gotID); err != nil || gotID != idStr {
		t.Fatalf("id roundtrip failed: %v %q", err, gotID)
	}
	if payload["result_bytes"].(json.Number).String() != strconvItoa(len(raw)) {
		t.Fatalf("result_bytes mismatch with large id")
	}

	// An id exceeding 128 bytes must be rejected before any RPC output.
	bad := RequestID{IsString: true, Str: strings.Repeat("a", 129)}
	_, err = NewEncoder(MaxRPCBytes).EncodeQueryResult(bad, "qid", 1, cols, res)
	if CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("oversized id must be invalid arguments, got %v", err)
	}

	// Quotes, backslashes, control characters and emoji in cell text all
	// survive the double JSON encoding unchanged.
	cell := "quote\" slash\\ newline\n tab\t ctrl\x01 中文 😀"
	res2 := QueryResult{Columns: cols, Rows: []Row{{"1", cell}}, ObservedRows: 1}
	raw2, err := NewEncoder(MaxRPCBytes).EncodeQueryResult(RequestID{Int: 7}, "qid", 1, cols, res2)
	if err != nil {
		t.Fatalf("encode escaping: %v", err)
	}
	_, payload2 := decodeEnvelope(t, raw2)
	got := payload2["rows"].([]any)[0].([]any)[1].(string)
	if got != cell {
		t.Fatalf("escaped cell roundtrip mismatch: %q vs %q", got, cell)
	}
}

func TestEncodeMetadataTooLargeReturnsSmallError(t *testing.T) {
	enc := NewEncoder(MaxRPCBytes)
	// A meta payload (schema listing) far above the RPC budget falls back to
	// a fixed small failure envelope within budget.
	huge := ListTablesPayload{
		QueryID: "qid", Status: "succeeded", SchemaVersion: 1,
		Tables: make([]TableActionPayload, 4000),
	}
	for i := range huge.Tables {
		huge.Tables[i] = TableActionPayload{
			TableID: "t", DisplayName: strings.Repeat("d", 100), Actions: []string{"discover"},
		}
	}
	raw, err := enc.EncodeMeta(RequestID{Int: 1}, "qid", huge)
	if err != nil {
		t.Fatalf("meta fallback: %v", err)
	}
	_, payload := decodeEnvelope(t, raw)
	if payload["status"] != "error" || payload["error_code"] != string(CodeOutputEncodingError) {
		t.Fatalf("expected OUTPUT_ENCODING_ERROR payload, got %v", payload)
	}
	if strings.Contains(string(raw), "dddddd") {
		t.Fatalf("oversized metadata leaked into fallback RPC")
	}
	if len(raw) > MaxRPCBytes {
		t.Fatalf("fallback exceeded budget")
	}
}

func TestEncodeFailureFixedPayloadAndBudget(t *testing.T) {
	enc := NewEncoder(MaxRPCBytes)
	raw, err := enc.EncodeFailure(RequestID{Int: 9}, "11111111-2222-3333-4444-555555555555", CodePermissionDenied)
	if err != nil {
		t.Fatalf("encode failure: %v", err)
	}
	_, payload := decodeEnvelope(t, raw)
	if payload["status"] != "denied" || payload["error_code"] != string(CodePermissionDenied) {
		t.Fatalf("unexpected failure payload: %v", payload)
	}
	if _, ok := payload["rows"]; ok {
		t.Fatalf("failure payload must not include rows")
	}
	if payload["query_id"] != "11111111-2222-3333-4444-555555555555" {
		t.Fatalf("query_id missing")
	}
	// Invalid/unknown codes are normalized to a fixed valid code.
	raw2, err := enc.EncodeFailure(RequestID{Int: 9}, "q", Code("RAW_DRIVER_ERROR: secret dsn"))
	if err != nil {
		t.Fatalf("encode failure invalid code: %v", err)
	}
	_, payload2 := decodeEnvelope(t, raw2)
	if payload2["error_code"] != string(CodeInvalidArguments) {
		t.Fatalf("unknown code must normalize, got %v", payload2["error_code"])
	}
	if strings.Contains(string(raw2), "secret") || strings.Contains(string(raw2), "DSN") {
		t.Fatalf("foreign code text leaked into RPC")
	}
	// A tiny budget that cannot fit the failure envelope returns an error
	// rather than producing invalid/partial JSON.
	if _, err := NewEncoder(32).EncodeFailure(RequestID{Int: 9}, "q", CodePermissionDenied); err == nil {
		t.Fatalf("failure envelope above budget must return error")
	}
}

func TestEncoderRowValidation(t *testing.T) {
	enc := NewEncoder(MaxRPCBytes)
	cols := []CompiledColumn{
		{FieldID: "b", Type: TypeBigInt, Encoding: EncodingString},
		{FieldID: "u", Type: TypeBigIntUnsigned, Encoding: EncodingString},
		{FieldID: "d", Type: TypeDecimal, Encoding: EncodingString, Decimal: &DecimalPrecision{Precision: 8, Scale: 2}},
		{FieldID: "i", Type: TypeInt, Encoding: EncodingNumber},
		{FieldID: "f", Type: TypeFloat, Encoding: EncodingApprox},
		{FieldID: "dt", Type: TypeDateTime, Encoding: EncodingDateTime},
		{FieldID: "t", Type: TypeText, Encoding: EncodingString},
	}
	// Valid row including NULLs, canonical strings, unicode text, datetime.
	good := Row{
		"9223372036854775807", "18446744073709551615", "123.40", int64(-5), 1.5,
		"2026-12-22 23:59:59", "line1\nline2\t中文😀",
	}
	res := QueryResult{Columns: cols, Rows: []Row{good}, ObservedRows: 1}
	raw, err := enc.EncodeQueryResult(RequestID{Int: 1}, "qid", 1, cols, res)
	if err != nil {
		t.Fatalf("valid row encode: %v", err)
	}
	_, payload := decodeEnvelope(t, raw)
	out := payload["rows"].([]any)[0].([]any)
	if out[0] != "9223372036854775807" || out[1] != "18446744073709551615" || out[2] != "123.40" {
		t.Fatalf("decimal-like outputs must be strings: %#v", out)
	}
	if out[5] != "2026-12-22 23:59:59" {
		t.Fatalf("datetime must keep raw no-timezone string: %#v", out[5])
	}
	if out[6] != "line1\nline2\t中文😀" {
		t.Fatalf("text roundtrip: %#v", out[6])
	}

	// NULL values encode as JSON null, never empty string defaults.
	nullRow := Row{nil, nil, nil, nil, nil, nil, nil}
	resNull := QueryResult{Columns: cols, Rows: []Row{nullRow}, ObservedRows: 1}
	rawNull, err := enc.EncodeQueryResult(RequestID{Int: 1}, "qid", 1, cols, resNull)
	if err != nil {
		t.Fatalf("null row: %v", err)
	}
	_, pNull := decodeEnvelope(t, rawNull)
	for i, v := range pNull["rows"].([]any)[0].([]any) {
		if v != nil {
			t.Errorf("column %d NULL became %#v", i, v)
		}
	}

	// Invalid values must produce OUTPUT_ENCODING_ERROR and no rows.
	badRows := []struct {
		name string
		row  Row
	}{
		{"bigint as number", Row{float64(9007199254740993), "1", "1.0", int64(1), 1.0, "2026-01-01 00:00:00", "x"}},
		{"bigint null vs zero date", Row{"1", "1", "1.0", int64(1), 1.0, "0000-00-00 00:00:00", "x"}},
		{"zero date", Row{"1", "1", "1.0", int64(1), 1.0, "0000-00-00", "x"}},
		{"invalid date", Row{"1", "1", "1.0", int64(1), 1.0, "2026-13-40 25:61:61", "x"}},
		{"non-finite float", Row{"1", "1", "1.0", int64(1), "NaN", "2026-01-01 00:00:00", "x"}},
		{"invalid utf8 text", Row{"1", "1", "1.0", int64(1), 1.0, "2026-01-01 00:00:00", string([]byte{0xff, 0xfe})}},
		{"int overflow", Row{"1", "1", "1.0", int64(2147483648), 1.0, "2026-01-01 00:00:00", "x"}},
		{"decimal non-canonical", Row{"1", "1", "01.0", int64(1), 1.0, "2026-01-01 00:00:00", "x"}},
		{"unsigned negative", Row{"1", "-1", "1.0", int64(1), 1.0, "2026-01-01 00:00:00", "x"}},
	}
	for _, tc := range badRows {
		res := QueryResult{Columns: cols, Rows: []Row{tc.row}, ObservedRows: 1}
		raw, err := enc.EncodeQueryResult(RequestID{Int: 1}, "qid", 1, cols, res)
		if err != nil {
			t.Fatalf("%s: encode should return failure RPC, got err %v", tc.name, err)
		}
		_, payload := decodeEnvelope(t, raw)
		if payload["status"] != "error" || payload["error_code"] != string(CodeOutputEncodingError) {
			t.Errorf("%s: expected OUTPUT_ENCODING_ERROR, got %v", tc.name, payload)
		}
		if _, ok := payload["rows"]; ok {
			t.Errorf("%s: failure must omit rows", tc.name)
		}
	}
}

func TestEncoderEnvelopeMatchesMCPToolResultShape(t *testing.T) {
	// The single TextContent result shape mirrors mcp-go's CallToolResult
	// JSON (content array with type/text; no structuredContent; isError
	// omitted on success). Verify by decoding the result object into a
	// struct with the same JSON tags.
	enc := NewEncoder(MaxRPCBytes)
	cols := queryColumns()
	res := QueryResult{Columns: cols, Rows: []Row{{"1", "v"}}, ObservedRows: 1}
	raw, err := enc.EncodeQueryResult(RequestID{Int: 3}, "qid", 1, cols, res)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var parsed struct {
		Result *struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			StructuredContent any  `json:"structuredContent,omitempty"`
			IsError           bool `json:"isError,omitempty"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if parsed.Result == nil || len(parsed.Result.Content) != 1 || parsed.Result.Content[0].Type != "text" {
		t.Fatalf("incompatible result shape: %s", raw)
	}
	if parsed.Result.StructuredContent != nil || parsed.Result.IsError {
		t.Fatalf("unexpected structuredContent/isError: %s", raw)
	}
	// No second JSON-RPC wrapping: exactly one top-level "jsonrpc" key.
	if bytes.Count(raw, []byte(`"jsonrpc"`)) != 1 {
		t.Fatalf("double-wrapped RPC detected")
	}
}

func TestEncodeFullBudgetAtMaximumRows(t *testing.T) {
	// Construct rows sized so total envelope lands near the 262144 limit;
	// verify final bytes are <= limit, valid JSON, and rows integer.
	enc := NewEncoder(MaxRPCBytes)
	cols := queryColumns()
	rows := make([]Row, 1000)
	for i := range rows {
		rows[i] = Row{int64(i + 1), strings.Repeat("y", 300)}
	}
	res := QueryResult{Columns: cols, Rows: rows, ObservedRows: 1000}
	raw, err := enc.EncodeQueryResult(
		RequestID{Int: 9007199254740991}, "11111111-2222-3333-4444-555555555555", 1, cols, res)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if len(raw) > MaxRPCBytes {
		t.Fatalf("over budget: %d", len(raw))
	}
	_, payload := decodeEnvelope(t, raw)
	if payload["row_count"].(json.Number).String() != strconvItoa(len(payload["rows"].([]any))) {
		t.Fatalf("row_count mismatch")
	}
	if payload["result_bytes"].(json.Number).String() != strconvItoa(len(raw)) {
		t.Fatalf("result_bytes mismatch")
	}
	if strings.Contains(string(raw), "yyyyyy") && payload["truncation_reason"] != "byte_limit" && len(raw) < 200000 {
		t.Fatalf("unexpected byte layout")
	}
}
