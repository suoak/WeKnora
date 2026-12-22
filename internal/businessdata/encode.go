package businessdata

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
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
}

// MetaPayload builds the successful/truncated query_business_data payload
// (without result_bytes) in deterministic field order.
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
type Encoder struct {
	// MaxBytes is the final UTF-8 JSON-RPC envelope budget (<=262144).
	MaxBytes int
}

// NewEncoder returns an encoder with the contract byte budget.
func NewEncoder(maxBytes int) *Encoder {
	if maxBytes <= 0 || maxBytes > MaxRPCBytes {
		maxBytes = MaxRPCBytes
	}
	return &Encoder{MaxBytes: maxBytes}
}

// EncodeQueryResult encodes query_business_data output into a complete
// JSON-RPC 2.0 response with a single TextContent whose text is the JSON
// payload, StructuredContent nil. It enforces the final UTF-8 byte budget
// iteratively: whole rows are removed (never truncated) until the complete
// envelope including escaped TextContent, request id and the self-referential
// result_bytes fits.
//
// status is "succeeded" or "truncated"; hasMore reflects the bounded scan.
// If even the empty result metadata cannot fit, a fixed small failure RPC is
// returned instead (OUTPUT_ENCODING_ERROR) within budget where possible.
func (e *Encoder) EncodeQueryResult(
	id RequestID,
	queryID string,
	schemaVersion int64,
	columns []CompiledColumn,
	result QueryResult,
) ([]byte, error) {
	if e == nil {
		e = NewEncoder(MaxRPCBytes)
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
	cols := make([]ColumnMeta, 0, len(columns))
	for _, col := range columns {
		cols = append(cols, ColumnMeta{
			FieldID: col.FieldID, Type: col.Type,
			Encoding: col.Encoding, Nullable: col.Nullable,
		})
	}
	encodedRows := make([][]json.RawMessage, 0, len(result.Rows))
	for _, row := range result.Rows {
		encoded, err := encodeRow(row, columns)
		if err != nil {
			return e.EncodeFailure(id, queryID, CodeOutputEncodingError)
		}
		encodedRows = append(encodedRows, encoded)
	}
	observed := result.ObservedRows
	if observed < len(result.Rows) {
		observed = len(result.Rows)
	}
	maxRows := len(encodedRows)
	for n := maxRows; n >= 0; n-- {
		payload := QuerySuccessPayload{
			QueryID:          queryID,
			SchemaVersion:    schemaVersion,
			Columns:          cols,
			Rows:             encodedRows[:n],
			RowCount:         n,
			ObservedRows:     observed,
			HasMore:          false,
			Truncated:        false,
			TruncationReason: "none",
		}
		switch {
		case n < maxRows:
			payload.Status = "truncated"
			payload.Truncated = true
			payload.TruncationReason = "byte_limit"
			payload.HasMore = true
		case result.HasMore:
			payload.Status = "truncated"
			payload.Truncated = true
			payload.TruncationReason = "row_limit"
			payload.HasMore = true
		default:
			payload.Status = "succeeded"
		}
		raw, err := e.encodeSuccessCandidate(id, payload)
		if err != nil {
			return nil, err
		}
		if raw != nil {
			return raw, nil
		}
	}
	// Even zero rows did not fit: fall back to a fixed small failure envelope.
	return e.EncodeFailure(id, queryID, CodeOutputEncodingError)
}

// EncodeFailure encodes a failed query_business_data call as a complete
// JSON-RPC response with fixed failure payload. If even the failure envelope
// cannot fit within MaxBytes (for example an extreme id with a tiny test
// budget), it returns an error without emitting a partial or invalid RPC.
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
	return e.wrapTextRPC(id, payloadBytes, true)
}

// EncodeMeta encodes list_data_tables or get_data_table_schema payloads.
// payload is marshalled deterministically; if the complete RPC would exceed
// MaxBytes a fixed small failure envelope is returned instead.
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
	raw, err := e.wrapTextRPC(id, payloadBytes, false)
	if err != nil {
		return e.EncodeFailure(id, queryID, CodeOutputEncodingError)
	}
	if raw == nil || len(raw) > e.MaxBytes {
		return e.EncodeFailure(id, queryID, CodeOutputEncodingError)
	}
	return raw, nil
}

// encodeSuccessCandidate renders the success payload with a converged
// result_bytes value. It returns nil without error when the final envelope
// exceeds MaxBytes so the caller can drop one more row.
func (e *Encoder) encodeSuccessCandidate(id RequestID, payload QuerySuccessPayload) ([]byte, error) {
	resultBytes := 0
	for attempt := 0; attempt < 8; attempt++ {
		payload.ResultBytes = resultBytes
		payloadBytes, err := json.Marshal(payload)
		if err != nil {
			return nil, nil
		}
		raw, err := e.wrapTextRPC(id, payloadBytes, false)
		if err != nil {
			return nil, err
		}
		if len(raw) > e.MaxBytes {
			return nil, nil
		}
		// Converge on the self-referential result_bytes: it must equal the
		// actual final full RPC byte length. Re-render until stable.
		if len(raw) == resultBytes {
			return raw, nil
		}
		resultBytes = len(raw)
	}
	return nil, nil
}

// wrapTextRPC builds {"jsonrpc":"2.0","id":<id>,"result":{"content":[{"type":"text","text":<escaped payload>}]}}.
// StructuredContent is nil and omitted. It validates JSON encoding and, when
// enforceBudget is true, rejects a final envelope above MaxBytes.
func (e *Encoder) wrapTextRPC(id RequestID, payload []byte, enforceBudget bool) ([]byte, error) {
	if !utf8.Valid(payload) {
		return nil, codeError(CodeOutputEncodingError)
	}
	textJSON := encodeJSONString(string(payload))
	var b strings.Builder
	b.Grow(len(textJSON) + 128)
	b.WriteString(`{"jsonrpc":"2.0","id":`)
	b.Write(id.EncodeJSON())
	b.WriteString(`,"result":{"content":[{"type":"text","text":`)
	b.Write(textJSON)
	b.WriteString(`}]}}`)
	raw := []byte(b.String())
	if !json.Valid(raw) {
		return nil, codeError(CodeOutputEncodingError)
	}
	if enforceBudget && len(raw) > e.MaxBytes {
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
		if err := validateDateTimeOutput(s); err != nil {
			return nil, err
		}
		return json.RawMessage(encodeJSONString(s)), nil
	case TypeVarchar, TypeText, TypeLongText:
		s, err := textOutput(v)
		if err != nil {
			return nil, err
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
		// When catalog precision is available it must be present for the
		// range check; without it (e.g. an aggregate result with computed
		// scale) canonical decimal syntax and scale bounds are checked
		// conservatively by validateDecimalSyntax.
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
	body := s
	if strings.HasPrefix(body, "-") {
		body = body[1:]
	}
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
		if body == "" || body == "0" {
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
	// Allow optional fractional seconds.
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
