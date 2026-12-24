package businessdata

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNumericBoundaries(t *testing.T) {
	catalog := syntheticCatalog()
	limits := DefaultQueryLimits()

	val := func(field string, v any) error {
		raw := mustJSON(t, map[string]any{
			"schema_version": 1, "table_id": "sample_table",
			"select": []any{map[string]any{"field": "id"}},
			"where":  map[string]any{"field": field, "op": "eq", "value": v},
		})
		_, err := DecodeQuery(raw, catalog, limits)
		return err
	}

	// bigint: canonical decimal strings around int64 boundaries.
	for _, ok := range []string{"0", "1", "-1", "9007199254740992", "9223372036854775807", "-9223372036854775808"} {
		if err := val("id", ok); err != nil {
			t.Errorf("bigint %q should decode: %v", ok, err)
		}
	}
	badBigints := []string{
		"", "-0", "00", "01", "+1", "-9223372036854775809", "9223372036854775808",
		"1.0", "1e3", " 1", "1 ", "0x10", "NaN", "Inf",
	}
	for _, bad := range badBigints {
		if err := val("id", bad); err == nil {
			t.Errorf("bigint %q should be rejected", bad)
		}
	}
	// bigint must reject JSON numbers even when integral.
	if err := val("id", json.Number("1")); err == nil {
		t.Log("note: json.Number marshals as number; raw test below")
	}
	rawNumber := []byte(`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],` +
		`"where":{"field":"id","op":"eq","value":1}}`)
	if _, err := DecodeQuery(rawNumber, catalog, limits); CodeOf(err) != CodeInvalidArguments {
		t.Errorf("bigint JSON number should be rejected, got %v", err)
	}
	rawBigNumber := []byte(`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],` +
		`"where":{"field":"id","op":"eq","value":9007199254740993}}`)
	if _, err := DecodeQuery(rawBigNumber, catalog, limits); CodeOf(err) != CodeInvalidArguments {
		t.Errorf("bigint >2^53 JSON number should be rejected, got %v", err)
	}

	// unsigned bigint: 0..uint64 max; leading '-' rejected.
	for _, ok := range []string{"0", "18446744073709551615"} {
		if err := val("counter", ok); err != nil {
			t.Errorf("uint64 %q should decode: %v", ok, err)
		}
	}
	for _, bad := range []string{"-1", "-0", "18446744073709551616", "01"} {
		if err := val("counter", bad); err == nil {
			t.Errorf("uint64 %q should be rejected", bad)
		}
	}

	// decimal(8,2): integer digits <= 6, fraction <= 2.
	for _, ok := range []string{"0", "0.00", "123.40", "999999.99", "-1.50", "-999999.99", "0.5", "1.2"} {
		if err := val("amount", ok); err != nil {
			t.Errorf("decimal %q should decode: %v", ok, err)
		}
	}
	badDecimals := []string{
		"00", "-0", "-0.00", "1234.567", "1000000", "0.001", "1.", ".5",
		"1e3", "1,000", "+1.00", "999999.999",
	}
	for _, bad := range badDecimals {
		if err := val("amount", bad); err == nil {
			t.Errorf("decimal %q should be rejected", bad)
		}
	}

	// int: safe JSON integers only within int32 range; floats rejected.
	if err := val("quantity", 2147483647); err != nil {
		t.Errorf("int max should decode: %v", err)
	}
	if err := val("quantity", -2147483648); err != nil {
		t.Errorf("int min should decode: %v", err)
	}
	for _, raw := range []string{
		`2147483648`, `-2147483649`, `1.0`, `1.5`, `1e2`, `9007199254740992`, `"1"`, `true`,
	} {
		rawReq := []byte(`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],` +
			`"where":{"field":"quantity","op":"eq","value":` + raw + `}}`)
		if _, err := DecodeQuery(rawReq, catalog, limits); CodeOf(err) != CodeInvalidArguments {
			t.Errorf("quantity value %s should be rejected, got %v", raw, err)
		}
	}

	// float/double: finite JSON numbers only, no strings/NaN/Inf.
	if err := val("ratio", 1.25); err != nil {
		t.Errorf("ratio finite number should decode: %v", err)
	}
	for _, raw := range []string{`"1.25"`, `1e999`, `true`, `null`} {
		rawReq := []byte(`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],` +
			`"where":{"field":"ratio","op":"eq","value":` + raw + `}}`)
		if err := val("ratio", json.RawMessage(raw)); err == nil {
			_ = rawReq
		}
	}
	for _, raw := range []string{`"1.25"`, `1e999`, `true`, `null`, `[1]`, `{}`} {
		rawReq := []byte(`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],` +
			`"where":{"field":"ratio","op":"eq","value":` + raw + `}}`)
		if _, err := DecodeQuery(rawReq, catalog, limits); err == nil {
			t.Errorf("ratio value %s should be rejected", raw)
		}
	}
}

func TestStringByteLimitDistinctFromMaxLength(t *testing.T) {
	catalog := syntheticCatalog()
	limits := DefaultQueryLimits()

	makeReq := func(v string) []byte {
		b, _ := json.Marshal(map[string]any{
			"schema_version": 1, "table_id": "sample_table",
			"select": []any{map[string]any{"field": "id"}},
			"where":  map[string]any{"field": "label", "op": "eq", "value": v},
		})
		return b
	}
	// 4096 bytes exactly allowed: 1365 * 3 + 1 = 4096 bytes ("界" is 3 bytes).
	ok := strings.Repeat("界", 1365) + "a"
	if len([]byte(ok)) != 4096 {
		t.Fatalf("fixture length wrong: %d", len([]byte(ok)))
	}
	if _, err := DecodeQuery(makeReq(ok), catalog, limits); err != nil {
		t.Fatalf("exact 4096-byte string should be accepted: %v", err)
	}
	tooBig := ok + "a"
	if len([]byte(tooBig)) != 4097 {
		t.Fatalf("fixture length wrong: %d", len([]byte(tooBig)))
	}
	if _, err := DecodeQuery(makeReq(tooBig), catalog, limits); CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("4097-byte string should be rejected, got %v", err)
	}
	// 4096 ASCII characters equal 4096 bytes and also pass.
	if _, err := DecodeQuery(makeReq(strings.Repeat("b", 4096)), catalog, limits); err != nil {
		t.Fatalf("4096 ASCII bytes should be accepted: %v", err)
	}
	// Column MaxChars metadata is never used as a byte bound: a 65-rune
	// multibyte value (195 bytes) passes the 4096-byte limit on varchar(64)
	// even though it exceeds the column's declared character length; the
	// catalog length only describes the column, it does not truncate input.
	child := syntheticCatalog()
	multibyte := strings.Repeat("界", 65)
	if len([]byte(multibyte)) != 195 {
		t.Fatalf("fixture byte length wrong: %d", len([]byte(multibyte)))
	}
	raw := mustJSON(t, map[string]any{
		"schema_version": 1, "table_id": "child_table",
		"select": []any{map[string]any{"field": "pair_a"}},
		"where":  map[string]any{"field": "note", "op": "eq", "value": multibyte},
	})
	if _, err := DecodeQuery(raw, child, limits); err != nil {
		t.Fatalf("multibyte value under 4096 bytes should decode: %v", err)
	}
}

func TestNullDateAndUnicodeHandling(t *testing.T) {
	catalog := syntheticCatalog()
	limits := DefaultQueryLimits()

	isNull := mustJSON(t, map[string]any{
		"schema_version": 1, "table_id": "sample_table",
		"select": []any{map[string]any{"field": "id"}},
		"where":  map[string]any{"field": "notes", "op": "is_null"},
	})
	q, err := DecodeQuery(isNull, catalog, limits)
	if err != nil {
		t.Fatalf("is_null on text should decode: %v", err)
	}
	if err := AuthorizeQuery(q, catalog, syntheticGrant()); err != nil {
		t.Fatalf("is_null on notes should authorize: %v", err)
	}
	if _, err := Compile(q, catalog, syntheticGrant(), limits); err != nil {
		t.Fatalf("is_null on notes should compile: %v", err)
	}

	// Date values stay raw strings; no implicit timezone or default.
	dateReq := mustJSON(t, map[string]any{
		"schema_version": 1, "table_id": "sample_table",
		"select": []any{map[string]any{"field": "id"}},
		"where": map[string]any{
			"and": []any{
				map[string]any{"field": "created_at", "op": "gte", "value": "2026-01-02 03:04:05"},
				map[string]any{"field": "created_at", "op": "is_not_null"},
			},
		},
	})
	if _, err := DecodeQuery(dateReq, catalog, limits); err != nil {
		t.Fatalf("datetime filter should decode: %v", err)
	}

	// Chinese, emoji and quotes/backslashes must stay literal values, not SQL.
	weird := "中文 😀 \"quote\" 'single' \\backslash\\ %pct_under -- ; DROP TABLE x"
	raw := mustJSON(t, map[string]any{
		"schema_version": 1, "table_id": "sample_table",
		"select": []any{map[string]any{"field": "id"}},
		"where":  map[string]any{"field": "label", "op": "prefix", "value": weird},
	})
	q2, err := DecodeQuery(raw, catalog, limits)
	if err != nil {
		t.Fatalf("unicode prefix should decode: %v", err)
	}
	cq, err := Compile(q2, catalog, syntheticGrant(), limits)
	if err != nil {
		t.Fatalf("unicode prefix should compile: %v", err)
	}
	tmpl := cq.SQLTemplate()
	if strings.Contains(tmpl, "DROP") || strings.Contains(tmpl, weird) {
		t.Fatalf("template leaked client value: %s", tmpl)
	}
	binds := cq.BindArgs()
	if len(binds) == 0 {
		t.Fatalf("expected bind values")
	}
	pat, ok := binds[0].(string)
	if !ok || !strings.Contains(pat, "DROP TABLE x") {
		t.Fatalf("prefix bind must be literal escaped pattern, got %#v", binds[0])
	}
	if !strings.Contains(pat, `\%`) || !strings.Contains(pat, `\_`) || !strings.HasSuffix(pat, `%`) {
		t.Fatalf("LIKE wildcards in prefix not escaped: %q", pat)
	}
}
