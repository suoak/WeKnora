package businessdata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Output hard limits from the D0 contract (10-G / 12).
const (
	MaxRPCBytes          = 262144
	MaxRPCRequestIDBytes = 128
	MaxRPCID             = int64(1)<<53 - 1
)

// RequestID is a validated JSON-RPC request id: either a string of at most
// 128 UTF-8 bytes or a safe integer with |id| <= 2^53-1. Floats, booleans,
// null, objects and over-range integers are rejected.
type RequestID struct {
	IsString bool
	Str      string
	Int      int64
}

// ParseRequestID validates a raw JSON-RPC id value from a client request.
func ParseRequestID(raw json.RawMessage) (RequestID, error) {
	node, err := parseStrictJSON(raw)
	if err != nil {
		return RequestID{}, err
	}
	switch node.kind {
	case kindString:
		if !utf8.ValidString(node.str) || len(node.str) > MaxRPCRequestIDBytes {
			return RequestID{}, fmt.Errorf("request id string exceeds 128 UTF-8 bytes")
		}
		return RequestID{IsString: true, Str: node.str}, nil
	case kindNumber:
		n, err := parseSafeJSONInteger(node.num)
		if err != nil || n < -MaxRPCID || n > MaxRPCID {
			return RequestID{}, fmt.Errorf("request id must be a safe integer")
		}
		return RequestID{Int: n}, nil
	default:
		return RequestID{}, fmt.Errorf("request id must be string or safe integer")
	}
}

// EncodeJSON writes the exact JSON representation of the id.
func (id RequestID) EncodeJSON() []byte {
	if id.IsString {
		return encodeJSONString(id.Str)
	}
	return []byte(strconv.FormatInt(id.Int, 10))
}

func encodeJSONString(s string) []byte {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(&b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return []byte(b.String())
}

// Row is one scanned row: values in output column order. The encoder accepts
// canonical column values per the D0 value encoding rules and never mutates
// or truncates a field.
type Row []any

// QueryResult is the in-memory result of a bounded scan. It is never logged
// or stored by this package.
type QueryResult struct {
	Columns []CompiledColumn
	Rows    []Row
	// ObservedRows is the number of rows actually consumed from the scan
	// (at most limit+1). RowCount is the number actually returned after byte
	// budget truncation.
	ObservedRows int
	// HasMore is true when the scan observed an extra row beyond its limit;
	// byte-budget truncation independently sets truncated/has_more.
	HasMore bool
	// Truncated and TruncationReason may be set by ScanRows when a row could
	// not be buffered within the scan byte bound. The encoder preserves the
	// reason even if all buffered rows fit the RPC budget.
	Truncated        bool
	TruncationReason string
}

// QuerySuccessPayload documents the successful/truncated query_business_data
// payload field order emitted inside the single TextContent. The encoder
// writes this shape incrementally; the struct is kept for contract clarity.
type QuerySuccessPayload struct {
	QueryID          string              `json:"query_id"`
	Status           string              `json:"status"`
	SchemaVersion    int64               `json:"schema_version"`
	Columns          []ColumnMeta        `json:"columns"`
	Rows             [][]json.RawMessage `json:"rows"`
	RowCount         int                 `json:"row_count"`
	ObservedRows     int                 `json:"observed_rows"`
	HasMore          bool                `json:"has_more"`
	Truncated        bool                `json:"truncated"`
	TruncationReason string              `json:"truncation_reason"`
	Keyset           [][]any             `json:"keyset,omitempty"`
	ResultBytes      int                 `json:"result_bytes"`
}

// ColumnMeta is the output column metadata for query_business_data.
type ColumnMeta struct {
	FieldID  string    `json:"field_id"`
	Type     FieldType `json:"type"`
	Encoding Encoding  `json:"encoding"`
	Nullable bool      `json:"nullable"`
}

// FailurePayload is the fixed failed-call payload. It never includes rows,
// hidden counts or driver details.
type FailurePayload struct {
	QueryID       string        `json:"query_id"`
	Status        FailureStatus `json:"status"`
	SchemaVersion *int64        `json:"schema_version,omitempty"`
	ErrorCode     Code          `json:"error_code"`
}

// TableActionPayload is one visible table entry for list_data_tables.
type TableActionPayload struct {
	TableID     string   `json:"table_id"`
	DisplayName string   `json:"display_name"`
	Actions     []string `json:"actions"`
}

// ListTablesPayload is the list_data_tables success payload.
type ListTablesPayload struct {
	QueryID       string               `json:"query_id"`
	Status        string               `json:"status"`
	SchemaVersion int64                `json:"schema_version"`
	Tables        []TableActionPayload `json:"tables"`
}

// FieldMeta is one visible field for get_data_table_schema.
type FieldMeta struct {
	FieldID    string    `json:"field_id"`
	Type       FieldType `json:"type"`
	Nullable   bool      `json:"nullable"`
	Encoding   Encoding  `json:"encoding"`
	AllowedOps []string  `json:"allowed_ops"`
}

// RelationMeta is one visible approved relation for get_data_table_schema.
type RelationMeta struct {
	RelationID    string `json:"relation_id"`
	TargetTableID string `json:"target_table_id"`
	Kind          string `json:"kind"`
}

// TableSchemaPayload is the get_data_table_schema success payload.
type TableSchemaPayload struct {
	QueryID       string         `json:"query_id"`
	Status        string         `json:"status"`
	SchemaVersion int64          `json:"schema_version"`
	TableID       string         `json:"table_id"`
	Fields        []FieldMeta    `json:"fields"`
	Relations     []RelationMeta `json:"relations"`
}

// Encoder produces complete JSON-RPC response bytes for business tools.
// MaxBytes may be set lower to tighten the budget; values above the hard
// MaxRPCBytes cap (including via struct literal or post-construction
// mutation) are clamped by effectiveMaxBytes on every call, so a caller can
// only tighten, never raise, the hard limit.
type Encoder struct {
	MaxBytes int
}

// NewEncoder returns an encoder with the requested budget (clamped to the
// contract hard cap).
func NewEncoder(maxBytes int) *Encoder {
	if maxBytes <= 0 || maxBytes > MaxRPCBytes {
		maxBytes = MaxRPCBytes
	}
	return &Encoder{MaxBytes: maxBytes}
}

// effectiveMaxBytes returns the enforced budget: at most MaxRPCBytes and,
// when MaxBytes is a positive lower value, that tightened value.
func (e *Encoder) effectiveMaxBytes() int {
	limit := MaxRPCBytes
	if e != nil && e.MaxBytes > 0 && e.MaxBytes < limit {
		limit = e.MaxBytes
	}
	return limit
}

// errRowTooLarge marks a valid row whose serialized value cannot fit the RPC
// budget; the row is dropped whole by the byte-limit rule, never truncated.
var errRowTooLarge = errors.New("row exceeds rpc byte budget")

// EncodeQueryResult encodes query_business_data output into a complete
// JSON-RPC 2.0 response with a single TextContent whose text is the JSON
// payload, StructuredContent nil. Rows are validated and encoded once; the
// largest whole-row prefix that fits the final UTF-8 byte budget is emitted
// (never truncating a field). It is the context-free compatibility wrapper
// around EncodeQueryResultContext.
func (e *Encoder) EncodeQueryResult(
	id RequestID,
	queryID string,
	schemaVersion int64,
	columns []CompiledColumn,
	result QueryResult,
) ([]byte, error) {
	start := time.Now()
	budget := NewAttemptBudget(start, DefaultQueryTimeoutSeconds)
	return e.EncodeQueryResultContext(context.Background(), budget, time.Now,
		id, queryID, schemaVersion, columns, result)
}

// EncodeQueryResultContext is EncodeQueryResult cooperating with the shared
// attempt budget and request context. Cancellation or deadline expiry during
// row encoding checkpoints aborts encoding immediately with CANCELED or
// TIMED_OUT and returns no partial bytes. A zero AttemptBudget is replaced
// with the hard default 5-second attempt, so encoding is always time-bounded.
func (e *Encoder) EncodeQueryResultContext(
	ctx context.Context,
	budget AttemptBudget,
	now NowFunc,
	id RequestID,
	queryID string,
	schemaVersion int64,
	columns []CompiledColumn,
	result QueryResult,
) ([]byte, error) {
	if e == nil {
		e = NewEncoder(MaxRPCBytes)
	}
	if now == nil {
		now = time.Now
	}
	if _, err := ParseRequestID([]byte(idJSON(id))); err != nil {
		return nil, codeError(CodeInvalidArguments)
	}
	if !validQueryID(queryID) || schemaVersion < 1 {
		return nil, codeError(CodeInvalidArguments)
	}
	maxColumns := DefaultQueryLimits().MaxSelect + DefaultQueryLimits().MaxAggregates
	if len(result.Rows) > DefaultMaxRows || len(columns) > maxColumns {
		return nil, codeError(CodeInvalidArguments)
	}
	if budget.StartedAt.IsZero() && budget.Total == 0 {
		// No caller-supplied shared budget: still bound encoding by the
		// hard default attempt so no path is unbounded.
		budget = NewAttemptBudget(now(), DefaultQueryTimeoutSeconds)
	}
	if err := checkEncodeAttempt(ctx, budget, now()); err != nil {
		return nil, err
	}
	maxBytes := e.effectiveMaxBytes()
	cols := make([]ColumnMeta, 0, len(columns))
	for _, col := range columns {
		cols = append(cols, ColumnMeta{
			FieldID: col.FieldID, Type: col.Type,
			Encoding: col.Encoding, Nullable: col.Nullable,
		})
	}
	colsJSON, err := json.Marshal(cols)
	if err != nil {
		return nil, codeError(CodeOutputEncodingError)
	}

	// Encode each row once into its JSON fragment. A row that exceeds the
	// hard budget or its per-value byte bound stops the row prefix; later
	// rows are never encoded. Invalid values fail closed with a small error.
	rowFragments := make([]string, 0, len(result.Rows))
	rowTooLarge := false
	bufferedRows := 0
	for i, row := range result.Rows {
		if i%32 == 0 {
			if err := checkEncodeAttempt(ctx, budget, now()); err != nil {
				return nil, err
			}
		}
		encoded, err := encodeRow(row, columns)
		if err != nil {
			if errors.Is(err, errRowTooLarge) {
				rowTooLarge = true
				break
			}
			return e.EncodeFailure(id, queryID, CodeOutputEncodingError)
		}
		fragment := "[" + joinRawJSON(encoded) + "]"
		if len(fragment) > maxBytes {
			rowTooLarge = true
			break
		}
		// Once the whole-row prefix already exceeds the hard/working budget,
		// later rows cannot be part of the largest fitting prefix: stop
		// encoding them so a hostile row list cannot force unbounded work.
		if bufferedRows+escapedJSONStringSize(fragment)+1 > maxBytes {
			rowTooLarge = true
			break
		}
		bufferedRows += escapedJSONStringSize(fragment) + 1
		rowFragments = append(rowFragments, fragment)
	}
	observed := result.ObservedRows
	if observed < len(result.Rows) {
		observed = len(result.Rows)
	}

	b := rpcBuilder{
		id:            id,
		queryID:       queryID,
		schemaVersion: schemaVersion,
		colsJSON:      string(colsJSON),
		maxBytes:      maxBytes,
	}
	fullRows := len(result.Rows)
	// Candidate row counts from fullRows down to 0; the fit function is O(1)
	// per candidate using prefix sums, so no repeated full re-rendering.
	k, raw, err := b.largestFittingPrefix(
		ctx, budget, now, rowFragments, fullRows, observed,
		rowTooLarge, result.Truncated, result.TruncationReason, result.HasMore,
	)
	if err != nil {
		if CodeOf(err) == CodeCanceled || CodeOf(err) == CodeTimedOut {
			return nil, err
		}
		// Even zero rows cannot fit the metadata budget: fixed small error.
		return e.EncodeFailure(id, queryID, CodeOutputEncodingError)
	}
	_ = k
	return raw, nil
}

func checkEncodeAttempt(ctx context.Context, budget AttemptBudget, now time.Time) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return codeError(CodeTimedOut)
		}
		return codeError(CodeCanceled)
	}
	return budget.CheckContext(ctx, now)
}

func joinRawJSON(parts []json.RawMessage) string {
	if len(parts) == 0 {
		return ""
	}
	var b strings.Builder
	size := len(parts) - 1
	for _, p := range parts {
		size += len(p)
	}
	b.Grow(size)
	for i, p := range parts {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(p)
	}
	return b.String()
}

// rpcBuilder assembles the success/truncated query payload incrementally.
// Row JSON fragments are escaped once; envelope byte lengths for every
// candidate row count are derived from prefix sums in O(1), so the encoder
// never re-marshals or re-escapes the whole payload per dropped row. Only
// the final chosen row prefix is rendered once.
type rpcBuilder struct {
	id            RequestID
	queryID       string
	schemaVersion int64
	colsJSON      string
	maxBytes      int
}

// candidateMeta describes truncation flags for a candidate row count k.
type candidateMeta struct {
	status     string
	truncated  bool
	hasMore    bool
	reason     string
	rowCount   int
	observed   int
	resultSize int
}

// largestFittingPrefix returns the final full RPC bytes for the largest
// whole-row prefix k that fits maxBytes. It computes lengths from prefix
// sums in O(1) per candidate (binary search over k) and renders the payload
// exactly once. If even k==0 does not fit, it returns
// CodeOutputEncodingError so the caller can emit a small failure envelope.
func (b *rpcBuilder) largestFittingPrefix(
	ctx context.Context,
	budget AttemptBudget,
	now NowFunc,
	rowFragments []string,
	fullRows int,
	observed int,
	rowTooLarge bool,
	scanTruncated bool,
	scanReason string,
	scanHasMore bool,
) (int, []byte, error) {
	// Precompute per-fragment escaped sizes and prefix sums once: O(total
	// row bytes). No candidate loop touches row content again.
	escapedPrefix := make([]int, len(rowFragments)+1)
	for i, frag := range rowFragments {
		if i%32 == 0 {
			if err := checkEncodeAttempt(ctx, budget, now()); err != nil {
				return 0, nil, err
			}
		}
		escapedPrefix[i+1] = escapedPrefix[i] + escapedJSONStringSize(frag)
	}
	maxK := len(rowFragments)
	idBytes := string(b.id.EncodeJSON())
	envelopeHead := `{"jsonrpc":"2.0","id":` + idBytes +
		`,"result":{"content":[{"type":"text","text":`
	envelopeTail := `}]}}`

	metaFor := func(k int) candidateMeta {
		m := candidateMeta{rowCount: k, observed: observed, reason: "none"}
		switch {
		case k < fullRows || rowTooLarge:
			m.status = "truncated"
			m.truncated = true
			m.reason = "byte_limit"
			m.hasMore = true
		case scanTruncated:
			m.status = "truncated"
			m.truncated = true
			m.reason = scanReason
			if m.reason == "" {
				m.reason = "byte_limit"
			}
			m.hasMore = true
		case scanHasMore:
			m.status = "truncated"
			m.truncated = true
			m.reason = "row_limit"
			m.hasMore = true
		default:
			m.status = "succeeded"
		}
		return m
	}
	payloadHead := func(m candidateMeta) string {
		return `{"query_id":` + string(encodeJSONString(b.queryID)) +
			`,"status":"` + m.status + `","schema_version":` + strconv.FormatInt(b.schemaVersion, 10) +
			`,"columns":` + b.colsJSON + `,"rows":[`
	}
	payloadTail := func(m candidateMeta) string {
		return `],"row_count":` + strconv.Itoa(m.rowCount) +
			`,"observed_rows":` + strconv.Itoa(m.observed) +
			`,"has_more":` + strconv.FormatBool(m.hasMore) +
			`,"truncated":` + strconv.FormatBool(m.truncated) +
			`,"truncation_reason":"` + m.reason +
			`","result_bytes":`
	}
	// fixedSize returns the final RPC byte length for candidate k, converged
	// on the self-referential result_bytes digit count.
	fixedSize := func(k int) (int, candidateMeta) {
		m := metaFor(k)
		head := payloadHead(m)
		tail := payloadTail(m)
		result := 0
		for attempt := 0; attempt < 8; attempt++ {
			payloadTailAndBytes := tail + strconv.Itoa(result) + "}"
			total := len(envelopeHead) + len(envelopeTail) + 2 +
				escapedJSONStringSize(head) + escapedJSONStringSize(payloadTailAndBytes) +
				escapedPrefix[k]
			if k > 1 {
				total += k - 1
			}
			if total == result {
				break
			}
			result = total
		}
		m.resultSize = result
		return result, m
	}
	render := func(k int, m candidateMeta) ([]byte, error) {
		if k < 0 || k > maxK {
			return nil, codeError(CodeInvalidArguments)
		}
		if err := checkEncodeAttempt(ctx, budget, now()); err != nil {
			return nil, err
		}
		var payload strings.Builder
		head := payloadHead(m)
		tail := payloadTail(m)
		resDigits := strconv.Itoa(m.resultSize)
		payload.Grow(len(head) + escapedPrefix[k] + k + len(tail) + len(resDigits) + 1)
		payload.WriteString(head)
		for i := 0; i < k; i++ {
			if i > 0 {
				payload.WriteByte(',')
			}
			payload.WriteString(rowFragments[i])
		}
		payload.WriteString(tail)
		payload.WriteString(resDigits)
		payload.WriteByte('}')
		raw := envelopeHead + string(encodeJSONString(payload.String())) + envelopeTail
		if len(raw) != m.resultSize {
			return nil, codeError(CodeOutputEncodingError)
		}
		if len(raw) > b.maxBytes || !json.Valid([]byte(raw)) {
			return nil, codeError(CodeOutputEncodingError)
		}
		return []byte(raw), nil
	}
	// Try the full row set first (common path).
	if size, m := fixedSize(maxK); size <= b.maxBytes {
		raw, err := render(maxK, m)
		if err != nil {
			return 0, nil, err
		}
		return maxK, raw, nil
	}
	// Binary search the largest fitting whole-row prefix.
	lo, hi := 0, maxK-1
	best := -1
	var bestMeta candidateMeta
	for lo <= hi {
		mid := (lo + hi) / 2
		if err := checkEncodeAttempt(ctx, budget, now()); err != nil {
			return 0, nil, err
		}
		if size, m := fixedSize(mid); size <= b.maxBytes {
			best = mid
			bestMeta = m
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	if best < 0 {
		// Even zero rows do not fit the metadata budget.
		return 0, nil, codeError(CodeOutputEncodingError)
	}
	raw, err := render(best, bestMeta)
	if err != nil {
		return 0, nil, err
	}
	return best, raw, nil
}

// EncodeFailure encodes a failed query_business_data call as a complete
// JSON-RPC response with fixed failure payload and MCP result isError=true.
// If even the failure envelope cannot fit within the effective budget, it
// returns an error without emitting a partial or invalid RPC.
func (e *Encoder) EncodeFailure(id RequestID, queryID string, code Code) ([]byte, error) {
	if e == nil {
		e = NewEncoder(MaxRPCBytes)
	}
	if !validQueryID(queryID) {
		return nil, codeError(CodeInvalidArguments)
	}
	if !code.Valid() {
		code = CodeInvalidArguments
	}
	payload := FailurePayload{
		QueryID:   queryID,
		Status:    code.FailureStatus(),
		ErrorCode: code,
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, codeError(CodeOutputEncodingError)
	}
	return e.wrapTextRPC(id, payloadBytes, true, true)
}

// EncodeMeta encodes list_data_tables or get_data_table_schema payloads.
// payload is marshalled deterministically; if the complete RPC would exceed
// the effective byte bound a fixed small failure envelope is returned.
func (e *Encoder) EncodeMeta(id RequestID, queryID string, payload any) ([]byte, error) {
	if e == nil {
		e = NewEncoder(MaxRPCBytes)
	}
	if !validQueryID(queryID) {
		return nil, codeError(CodeInvalidArguments)
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return e.EncodeFailure(id, queryID, CodeOutputEncodingError)
	}
	raw, err := e.wrapTextRPC(id, payloadBytes, false, false)
	if err != nil {
		return e.EncodeFailure(id, queryID, CodeOutputEncodingError)
	}
	if raw == nil || len(raw) > e.effectiveMaxBytes() {
		return e.EncodeFailure(id, queryID, CodeOutputEncodingError)
	}
	return raw, nil
}

// wrapTextRPC builds the single-TextContent result envelope. When isError is
// true the MCP result carries "isError":true; StructuredContent stays nil.
// When enforceBudget is true, a final envelope above the effective limit is
// rejected with OUTPUT_ENCODING_ERROR.
func (e *Encoder) wrapTextRPC(id RequestID, payload []byte, enforceBudget, isError bool) ([]byte, error) {
	if !utf8.Valid(payload) {
		return nil, codeError(CodeOutputEncodingError)
	}
	textJSON := encodeJSONString(string(payload))
	var b strings.Builder
	b.Grow(len(textJSON) + 160)
	b.WriteString(`{"jsonrpc":"2.0","id":`)
	b.Write(id.EncodeJSON())
	b.WriteString(`,"result":{"content":[{"type":"text","text":`)
	b.Write(textJSON)
	b.WriteByte('}') // close text content object
	b.WriteString(`]`)
	if isError {
		b.WriteString(`,"isError":true`)
	}
	b.WriteString(`}}`)
	raw := []byte(b.String())
	if !json.Valid(raw) {
		return nil, codeError(CodeOutputEncodingError)
	}
	if enforceBudget && len(raw) > e.effectiveMaxBytes() {
		return nil, codeError(CodeOutputEncodingError)
	}
	return raw, nil
}

// validQueryID bounds the server-issued query identifier: non-empty valid
// UTF-8, at most 64 bytes (UUID size), no control characters. It prevents
// silent replacement-character corruption in encoded responses.
func validQueryID(queryID string) bool {
	if queryID == "" || len(queryID) > 64 || !utf8.ValidString(queryID) {
		return false
	}
	for _, r := range queryID {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func idJSON(id RequestID) string {
	if id.IsString {
		return string(encodeJSONString(id.Str))
	}
	return strconv.FormatInt(id.Int, 10)
}

// escapedJSONStringSize returns the exact UTF-8 byte length of
// encodeJSONStringContent(s) (the JSON string literal without the enclosing
// quotes) for a valid JSON fragment/string.
func escapedJSONStringSize(s string) int {
	n := 0
	for _, r := range s {
		switch r {
		case '"', '\\', '\b', '\f', '\n', '\r', '\t':
			n += 2
		default:
			if r < 0x20 {
				n += 6
			} else if r < utf8.RuneSelf {
				n++
			} else {
				n += utf8.RuneLen(r)
			}
		}
	}
	return n
}

// encodeRow validates and converts one scanned row into canonical JSON
// column values according to the compiled column metadata. Rules:
//   - NULL stays JSON null (never an empty string default)
//   - bigint/unsigned/decimal must arrive as canonical decimal strings and
//     are emitted as JSON strings; numeric ints from the driver are validated
//     exactly and converted without float64
//   - int/tinyint emit JSON integers; float/double emit finite JSON numbers
//     (approximate marker is carried by column encoding)
//   - datetime keeps the original no-timezone string; zero/invalid dates are
//     rejected (OUTPUT_ENCODING_ERROR)
//   - []byte/string text must be valid UTF-8
//
// A valid value larger than the hard per-value byte bound returns
// errRowTooLarge so the caller can drop the whole row with byte_limit
// truncation instead of failing the whole response.
func encodeRow(row Row, columns []CompiledColumn) ([]json.RawMessage, error) {
	if len(row) != len(columns) {
		return nil, fmt.Errorf("row width mismatch")
	}
	out := make([]json.RawMessage, len(columns))
	for i, col := range columns {
		encoded, err := encodeColumnValue(row[i], col)
		if err != nil {
			return nil, err
		}
		out[i] = encoded
	}
	return out, nil
}

func encodeColumnValue(v any, col CompiledColumn) (json.RawMessage, error) {
	if v == nil {
		return json.RawMessage("null"), nil
	}
	switch col.Type {
	case TypeBigInt, TypeBigIntUnsigned, TypeDecimal:
		s, err := canonicalDecimalOutput(v, col.Type, col.Decimal)
		if err != nil {
			return nil, err
		}
		if len(s) > MaxRPCBytes {
			return nil, errRowTooLarge
		}
		return json.RawMessage(encodeJSONString(s)), nil
	case TypeInt, TypeTinyInt:
		n, err := exactOutputInteger(v)
		if err != nil {
			return nil, err
		}
		lo, hi := integerBounds(col.Type)
		if n < lo || n > hi {
			return nil, fmt.Errorf("integer out of range")
		}
		return json.RawMessage(strconv.FormatInt(n, 10)), nil
	case TypeFloat, TypeDouble:
		f, err := finiteOutputFloat(v)
		if err != nil {
			return nil, err
		}
		if !utf8.ValidString(strconv.FormatFloat(f, 'g', -1, 64)) {
			return nil, fmt.Errorf("invalid float")
		}
		return json.Marshal(f)
	case TypeDateTime:
		s, err := textOutput(v)
		if err != nil {
			return nil, err
		}
		if len(s) > MaxRPCBytes {
			return nil, errRowTooLarge
		}
		if err := validateDateTimeOutput(s); err != nil {
			return nil, err
		}
		return json.RawMessage(encodeJSONString(s)), nil
	case TypeVarchar, TypeText, TypeLongText:
		s, err := textOutput(v)
		if err != nil {
			return nil, err
		}
		if len(s) > MaxRPCBytes {
			return nil, errRowTooLarge
		}
		return json.RawMessage(encodeJSONString(s)), nil
	default:
		return nil, fmt.Errorf("unsupported output type")
	}
}

func canonicalDecimalOutput(v any, t FieldType, dec *DecimalPrecision) (string, error) {
	var s string
	switch x := v.(type) {
	case string:
		s = x
	case []byte:
		s = string(x)
	case int64:
		s = strconv.FormatInt(x, 10)
	case uint64:
		s = strconv.FormatUint(x, 10)
	case int:
		s = strconv.Itoa(x)
	case int32:
		s = strconv.FormatInt(int64(x), 10)
	default:
		return "", fmt.Errorf("decimal output must be string or exact integer")
	}
	if !utf8.ValidString(s) {
		return "", fmt.Errorf("invalid UTF-8")
	}
	field := Field{Type: t, Decimal: dec}
	if t == TypeDecimal {
		if dec == nil {
			if err := validateDecimalSyntax(s); err != nil {
				return "", err
			}
			return s, nil
		}
		if err := validateDecimalString(s, field); err != nil {
			return "", err
		}
		if !decimalFitsPrecision(s, dec.Precision, dec.Scale) {
			return "", fmt.Errorf("decimal value exceeds column precision/scale")
		}
		return s, nil
	}
	if err := validateDecimalString(s, field); err != nil {
		return "", err
	}
	return s, nil
}

// decimalFitsPrecision checks canonical decimal string magnitude against a
// DECIMAL(precision, scale) column without float64.
func decimalFitsPrecision(s string, precision, scale int) bool {
	body := strings.TrimPrefix(s, "-")
	intPart := body
	frac := ""
	if dot := strings.IndexByte(body, '.'); dot >= 0 {
		intPart = body[:dot]
		frac = body[dot+1:]
	}
	if len(frac) > scale {
		return false
	}
	intDigits := len(intPart)
	if intPart == "0" {
		intDigits = 0
	}
	return intDigits <= precision-scale
}

func validateDecimalSyntax(s string) error {
	if s == "" {
		return fmt.Errorf("empty decimal")
	}
	body := s
	if s[0] == '-' {
		body = s[1:]
		if body == "" || isZeroDecimalLiteral(body) {
			return fmt.Errorf("negative zero not canonical")
		}
	}
	intPart := body
	frac := ""
	if dot := strings.IndexByte(body, '.'); dot >= 0 {
		intPart = body[:dot]
		frac = body[dot+1:]
		if frac == "" || strings.IndexByte(frac, '.') >= 0 {
			return fmt.Errorf("invalid decimal")
		}
	}
	if intPart == "" || !allDigits(intPart) || (frac != "" && !allDigits(frac)) {
		return fmt.Errorf("invalid decimal")
	}
	if len(intPart) > 1 && intPart[0] == '0' {
		return fmt.Errorf("leading zero not canonical")
	}
	return nil
}

func exactOutputInteger(v any) (int64, error) {
	switch x := v.(type) {
	case int64:
		return x, nil
	case int:
		return int64(x), nil
	case int32:
		return int64(x), nil
	case uint64:
		if x > uint64(MaxRPCID) {
			return 0, fmt.Errorf("integer out of safe range")
		}
		return int64(x), nil
	case uint32:
		return int64(x), nil
	case int16:
		return int64(x), nil
	case int8:
		return int64(x), nil
	case string:
		n, err := strconv.ParseInt(x, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid integer string")
		}
		return n, nil
	default:
		return 0, fmt.Errorf("invalid integer output")
	}
}

func finiteOutputFloat(v any) (float64, error) {
	var f float64
	switch x := v.(type) {
	case float64:
		f = x
	case float32:
		f = float64(x)
	case string:
		parsed, err := strconv.ParseFloat(x, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid float string")
		}
		f = parsed
	default:
		return 0, fmt.Errorf("invalid float output")
	}
	if f != f || f > 1.7976931348623157e308 || f < -1.7976931348623157e308 {
		return 0, fmt.Errorf("non-finite float")
	}
	return f, nil
}

func textOutput(v any) (string, error) {
	var s string
	switch x := v.(type) {
	case string:
		s = x
	case []byte:
		s = string(x)
	default:
		return "", fmt.Errorf("text output must be string or bytes")
	}
	if !utf8.ValidString(s) {
		return "", fmt.Errorf("invalid UTF-8")
	}
	return s, nil
}

// validateDateTimeOutput rejects zero dates ("0000-00-00...") and malformed
// datetime values rather than inventing a timezone or default. Accepted form
// is YYYY-MM-DD or YYYY-MM-DD HH:MM:SS with optional fractional seconds, and
// optional fractional .0-6 digits. No timezone conversion is performed.
func validateDateTimeOutput(s string) error {
	if s == "" {
		return fmt.Errorf("empty datetime")
	}
	if len(s) < 10 || len(s) > 26 {
		return fmt.Errorf("invalid datetime length")
	}
	if s[4] != '-' || s[7] != '-' {
		return fmt.Errorf("invalid datetime format")
	}
	year, err := strconv.Atoi(s[0:4])
	if err != nil || year < 1000 || year > 9999 {
		return fmt.Errorf("invalid or zero year")
	}
	month, err := strconv.Atoi(s[5:7])
	if err != nil || month < 1 || month > 12 {
		return fmt.Errorf("invalid month")
	}
	day, err := strconv.Atoi(s[8:10])
	if err != nil || day < 1 || day > daysInMonth(year, month) {
		return fmt.Errorf("invalid day")
	}
	if len(s) == 10 {
		return nil
	}
	if s[10] != ' ' && s[10] != 'T' {
		return fmt.Errorf("invalid datetime separator")
	}
	rest := s[11:]
	timePart := rest
	if dot := strings.IndexByte(rest, '.'); dot >= 0 {
		frac := rest[dot+1:]
		if frac == "" || len(frac) > 6 || !allDigits(frac) {
			return fmt.Errorf("invalid fractional seconds")
		}
		timePart = rest[:dot]
	}
	if len(timePart) != 8 || timePart[2] != ':' || timePart[5] != ':' {
		return fmt.Errorf("invalid time format")
	}
	hour, err1 := strconv.Atoi(timePart[0:2])
	minute, err2 := strconv.Atoi(timePart[3:5])
	second, err3 := strconv.Atoi(timePart[6:8])
	if err1 != nil || err2 != nil || err3 != nil ||
		hour < 0 || hour > 23 || minute < 0 || minute > 59 || second < 0 || second > 59 {
		return fmt.Errorf("invalid time value")
	}
	return nil
}

func daysInMonth(year, month int) int {
	switch month {
	case 2:
		if (year%4 == 0 && year%100 != 0) || year%400 == 0 {
			return 29
		}
		return 28
	case 4, 6, 9, 11:
		return 30
	default:
		return 31
	}
}
