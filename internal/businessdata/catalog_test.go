package businessdata

import (
	"strings"
	"testing"
)

func TestCatalogValidate(t *testing.T) {
	if err := syntheticCatalog().Validate(); err != nil {
		t.Fatalf("synthetic catalog must validate: %v", err)
	}
	bad := []struct {
		name   string
		mutate func(*Catalog)
	}{
		{"zero version", func(c *Catalog) { c.Version = 0 }},
		{"invalid table id", func(c *Catalog) { c.Tables[0].TableID = "Bad-Table" }},
		{"duplicate table", func(c *Catalog) { c.Tables = append(c.Tables, c.Tables[0]) }},
		{"invalid field id", func(c *Catalog) { c.Tables[0].Fields[0].FieldID = "1bad" }},
		{"duplicate field", func(c *Catalog) {
			c.Tables[0].Fields = append(c.Tables[0].Fields, c.Tables[0].Fields[0])
		}},
		{"unsafe physical field", func(c *Catalog) { c.Tables[0].Fields[0].PhysicalName = "id; DROP TABLE x" }},
		{"reserved physical field", func(c *Catalog) { c.Tables[0].Fields[0].PhysicalName = "select" }},
		{"decimal without precision", func(c *Catalog) { c.Tables[0].Fields[2].Decimal = nil }},
		{"decimal bad scale", func(c *Catalog) {
			c.Tables[0].Fields[2].Decimal = &DecimalPrecision{Precision: 2, Scale: 5}
		}},
		{"stable key unknown", func(c *Catalog) { c.Tables[0].StableSortKey = []string{"missing"} }},
		{"relation unknown target", func(c *Catalog) { c.Relations[0].TargetTableID = "missing" }},
		{"relation no keys", func(c *Catalog) { c.Relations[0].Keys = nil }},
		{"relation duplicate", func(c *Catalog) { c.Relations = append(c.Relations, c.Relations[0]) }},
	}
	for _, tc := range bad {
		c := syntheticCatalog()
		tc.mutate(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: expected catalog validation error", tc.name)
		}
	}
}

func TestQuoteIdentAndIdentifierRules(t *testing.T) {
	if got := QuoteIdent("simple_name"); got != "`simple_name`" {
		t.Fatalf("quote = %q", got)
	}
	// Defensive escaping even though catalog identifiers are pre-validated.
	if got := QuoteIdent("a`b"); got != "`a``b`" {
		t.Fatalf("embedded backtick quote = %q", got)
	}
	valid := []string{"a", "abc", "a1_b2", strings.Repeat("a", 64)}
	for _, id := range valid {
		if !IsValidIdentifier(id) {
			t.Errorf("identifier %q should be valid", id)
		}
	}
	invalid := []string{"", "A", "1abc", "a-b", "a.b", "a b", "a`b", "a;b", strings.Repeat("a", 65), "表"}
	for _, id := range invalid {
		if IsValidIdentifier(id) {
			t.Errorf("identifier %q should be invalid", id)
		}
	}
}

func TestCompileRejectsUnsafeCatalogPhysicalName(t *testing.T) {
	cat := syntheticCatalog()
	// A catalog that bypasses Validate and carries an injection-looking
	// physical table name must fail closed at compile time, never quoted.
	cat.Tables[0].PhysicalName = "sample_table`; DROP TABLE x; --"
	q, err := DecodeQuery(mustJSON(t, sampleQuery(nil)), cat, DefaultQueryLimits())
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, err := Compile(q, cat, syntheticGrant(), DefaultQueryLimits()); CodeOf(err) != CodePermissionDenied {
		t.Fatalf("unsafe physical table name must be denied, got %v", err)
	}
	// Same for a field physical name.
	cat2 := syntheticCatalog()
	cat2.Tables[0].Fields[0].PhysicalName = "id; DROP TABLE x"
	q2, err := DecodeQuery(mustJSON(t, sampleQuery(nil)), cat2, DefaultQueryLimits())
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, err := Compile(q2, cat2, syntheticGrant(), DefaultQueryLimits()); CodeOf(err) != CodePermissionDenied {
		t.Fatalf("unsafe physical field name must be denied, got %v", err)
	}
}

func TestEncodeDecimalPrecisionAndUnsignedBoundaries(t *testing.T) {
	enc := NewEncoder(MaxRPCBytes)
	cols := []CompiledColumn{
		{
			FieldID: "amount", Type: TypeDecimal, Encoding: EncodingString,
			Decimal: &DecimalPrecision{Precision: 8, Scale: 2},
		},
		{FieldID: "counter", Type: TypeBigIntUnsigned, Encoding: EncodingString},
		{FieldID: "id", Type: TypeBigInt, Encoding: EncodingString},
	}
	okRows := []Row{
		{"999999.99", "18446744073709551615", "9223372036854775807"},
		{"-999999.99", "0", "-9223372036854775808"},
	}
	res := QueryResult{Columns: cols, Rows: okRows, ObservedRows: 2}
	raw, err := enc.EncodeQueryResult(RequestID{Int: 1}, "qid", 1, cols, res)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	_, payload := decodeEnvelope(t, raw)
	if payload["status"] != "succeeded" {
		t.Fatalf("expected succeeded, got %v", payload["status"])
	}
	out := payload["rows"].([]any)
	if out[0].([]any)[0] != "999999.99" || out[0].([]any)[2] != "9223372036854775807" {
		t.Fatalf("canonical decimal strings changed: %#v", out[0])
	}

	badVals := []struct {
		name string
		row  Row
	}{
		{"decimal precision overflow", Row{"1000000.00", "0", "0"}},
		{"decimal scale overflow", Row{"1.234", "0", "0"}},
		{"decimal exponent", Row{"1e3", "0", "0"}},
		{"decimal empty", Row{"", "0", "0"}},
		{"unsigned overflow", Row{"0", "18446744073709551616", "0"}},
		{"bigint overflow", Row{"0", "0", "9223372036854775808"}},
		{"bigint json number", Row{"0", "0", float64(1)}},
		{"bigint negative zero", Row{"0", "0", "-0"}},
	}
	for _, tc := range badVals {
		res := QueryResult{Columns: cols, Rows: []Row{tc.row}, ObservedRows: 1}
		raw, err := enc.EncodeQueryResult(RequestID{Int: 1}, "qid", 1, cols, res)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		_, payload := decodeEnvelope(t, raw)
		if payload["status"] != "error" || payload["error_code"] != string(CodeOutputEncodingError) {
			t.Errorf("%s: expected OUTPUT_ENCODING_ERROR, got %v", tc.name, payload)
		}
		if _, hasRows := payload["rows"]; hasRows {
			t.Errorf("%s: failure leaked rows", tc.name)
		}
	}
}

func TestEncoderRejectsInvalidQueryIDAndSchemaVersion(t *testing.T) {
	enc := NewEncoder(MaxRPCBytes)
	cols := queryColumns()
	res := QueryResult{Columns: cols, Rows: []Row{{"1", "a"}}, ObservedRows: 1}
	for _, qid := range []string{"", "bad\x00id", "bad\xffid", strings.Repeat("q", 65)} {
		if _, err := enc.EncodeQueryResult(RequestID{Int: 1}, qid, 1, cols, res); CodeOf(err) != CodeInvalidArguments {
			t.Errorf("invalid query_id %q should fail INVALID_ARGUMENTS, got %v", qid, err)
		}
	}
	if _, err := enc.EncodeQueryResult(RequestID{Int: 1}, "qid", 0, cols, res); CodeOf(err) != CodeInvalidArguments {
		t.Errorf("schema_version 0 should be invalid")
	}
	_, err := enc.EncodeFailure(RequestID{Int: 1}, "bad\xffid", CodePermissionDenied)
	if CodeOf(err) != CodeInvalidArguments {
		t.Errorf("failure with invalid query_id should be rejected")
	}
	if _, err := enc.EncodeMeta(RequestID{Int: 1}, "", ListTablesPayload{}); CodeOf(err) != CodeInvalidArguments {
		t.Errorf("meta with empty query_id should be rejected")
	}
}
