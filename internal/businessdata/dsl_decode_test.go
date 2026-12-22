package businessdata

import (
	"encoding/json"
	"strings"
	"testing"
)

func synSelect(field string) []any {
	return []any{map[string]any{"field": field}}
}

func synQueryBody(extra map[string]any) map[string]any {
	body := map[string]any{
		"schema_version": 1,
		"table_id":       "sample_table",
		"select":         synSelect("id"),
	}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

func TestDecodeQuerySamplesFromD0Contract(t *testing.T) {
	catalog := syntheticCatalog()
	limits := DefaultQueryLimits()

	// All fixtures below are synthetic; they mirror the 07 schema shapes.
	accept := []struct {
		name string
		raw  map[string]any
	}{
		{"minimal", synQueryBody(nil)},
		{"bigint_string", synQueryBody(map[string]any{
			"where": map[string]any{"field": "id", "op": "eq", "value": "9007199254740993"},
		})},
		{"decimal_exact", synQueryBody(map[string]any{
			"where": map[string]any{"field": "amount", "op": "eq", "value": "123.40"},
		})},
		{"prefix_string", synQueryBody(map[string]any{
			"where": map[string]any{"field": "label", "op": "prefix", "value": "sample"},
		})},
		{"where_null", synQueryBody(map[string]any{"where": nil})},
	}
	for _, tc := range accept {
		raw, _ := json.Marshal(tc.raw)
		if _, err := DecodeQuery(raw, catalog, limits); err != nil {
			t.Errorf("%s: expected accept, got %v", tc.name, err)
		}
	}

	reject := []struct {
		name string
		raw  map[string]any
		code Code
	}{
		{"bigint_json_number", synQueryBody(map[string]any{
			"where": map[string]any{"field": "id", "op": "eq", "value": 9007199254740993},
		}), CodeInvalidArguments},
		{"uint64_overflow", synQueryBody(map[string]any{
			"where": map[string]any{"field": "counter", "op": "eq", "value": "18446744073709551616"},
		}), CodeInvalidArguments},
		{"decimal_exponent", synQueryBody(map[string]any{
			"where": map[string]any{"field": "amount", "op": "eq", "value": "1e3"},
		}), CodeInvalidArguments},
		{"prefix_number", synQueryBody(map[string]any{
			"where": map[string]any{"field": "label", "op": "prefix", "value": 2},
		}), CodeInvalidArguments},
		{"utf8_value_over_byte_limit", synQueryBody(map[string]any{
			"where": map[string]any{"field": "label", "op": "eq", "value": strings.Repeat("界", 1400)},
		}), CodeInvalidArguments},
		{"raw_sql_key", synQueryBody(map[string]any{"sql": "SELECT 1"}), CodeInvalidArguments},
		{"limit_1001", synQueryBody(map[string]any{"limit": 1001}), CodeInvalidArguments},
		{"system_table_path", map[string]any{
			"schema_version": 1, "table_id": "system_schema.tables", "select": synSelect("id"),
		}, CodeInvalidArguments},
		{"unknown_catalog_table", map[string]any{
			"schema_version": 1, "table_id": "other_table", "select": synSelect("id"),
		}, CodePermissionDenied},
		{"duplicate_select", synQueryBody(map[string]any{
			"select": []any{map[string]any{"field": "id"}, map[string]any{"field": "id"}},
		}), CodeInvalidArguments},
		{"duplicate_group", map[string]any{
			"schema_version": 1, "table_id": "sample_table", "select": synSelect("label"),
			"group_by": []any{"label", "label"},
			"order_by": []any{map[string]any{"field": "label", "direction": "asc"}},
		}, CodeInvalidArguments},
		{"duplicate_order_direction", synQueryBody(map[string]any{
			"order_by": []any{
				map[string]any{"field": "id", "direction": "asc"},
				map[string]any{"field": "id", "direction": "desc"},
			},
		}), CodeInvalidArguments},
		{"array_null", synQueryBody(map[string]any{"joins": nil}), CodeInvalidArguments},
		{"comparison_null", synQueryBody(map[string]any{
			"where": map[string]any{"field": "label", "op": "eq", "value": nil},
		}), CodeInvalidArguments},
		{"relation_empty", synQueryBody(map[string]any{
			"joins": []any{map[string]any{"relation_id": "", "kind": "left"}},
		}), CodeInvalidArguments},
		{"unverified_relation", synQueryBody(map[string]any{
			"joins": []any{map[string]any{"relation_id": "example_relation", "kind": "left"}},
		}), CodeRelationUnverified},
		{"min_without_project", synQueryBody(map[string]any{
			"select":     []any{},
			"aggregates": []any{map[string]any{"id": "a1", "op": "min", "field": "hidden_value"}},
		}), ""},
		{"missing_filter_acl", synQueryBody(map[string]any{
			"where": map[string]any{"field": "hidden_value", "op": "eq", "value": "a"},
		}), ""},
		{"text_order", synQueryBody(map[string]any{
			"order_by": []any{map[string]any{"field": "notes", "direction": "asc"}},
		}), CodeQueryBudgetExceeded},
	}
	for _, tc := range reject {
		raw, _ := json.Marshal(tc.raw)
		q, err := DecodeQuery(raw, catalog, limits)
		if err == nil && tc.code != "" {
			t.Errorf("%s: expected decode error %s, got query", tc.name, tc.code)
			continue
		}
		if tc.code == "" {
			// decode may succeed structurally; ACL/compile must reject.
			if err == nil {
				if aerr := AuthorizeQuery(q, catalog, syntheticGrant()); aerr == nil {
					t.Errorf("%s: expected ACL rejection", tc.name)
				}
			}
		}
	}
}

func TestDecodeQueryStrictJSONBoundaries(t *testing.T) {
	catalog := syntheticCatalog()
	limits := DefaultQueryLimits()

	bad := []string{
		`{"schema_version":1,"schema_version":1,"table_id":"sample_table","select":[]}`,
		`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id","field":"id"}]}`,
		`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}]} trailing`,
		`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}]`,
	}
	for _, raw := range bad {
		if _, err := DecodeQuery([]byte(raw), catalog, limits); CodeOf(err) != CodeInvalidArguments {
			t.Errorf("strict JSON boundary not rejected: %s => %v", raw, err)
		}
	}
	// Invalid UTF-8 bytes inside a JSON string must be rejected.
	prefix := `{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],` +
		`"where":{"field":"label","op":"eq","value":"`
	invalid := []byte(prefix + "\xff\xfe" + `"}}`)
	if _, err := DecodeQuery(invalid, catalog, limits); CodeOf(err) != CodeInvalidArguments {
		t.Errorf("invalid UTF-8 not rejected: %v", err)
	}
	// Lone surrogate escape must be rejected.
	lone := prefix + `\ud800"}}`
	if _, err := DecodeQuery([]byte(lone), catalog, limits); CodeOf(err) != CodeInvalidArguments {
		t.Errorf("lone surrogate not rejected: %v", err)
	}
	// Request > 64KiB rejected.
	big := []byte(prefix + strings.Repeat("a", 70000) + `"}}`)
	if _, err := DecodeQuery(big, catalog, limits); CodeOf(err) != CodeInvalidArguments {
		t.Errorf("oversized request not rejected: %v", err)
	}
}

func TestDecodeQueryLimitsDepthLeavesIn(t *testing.T) {
	catalog := syntheticCatalog()
	limits := DefaultQueryLimits()

	// Depth 4 is allowed: and > and > and > leaf (depth counted from 1).
	leaf := map[string]any{"field": "label", "op": "eq", "value": "x"}
	deepOK := synQueryBody(map[string]any{
		"where": map[string]any{"and": []any{map[string]any{"and": []any{map[string]any{"and": []any{
			leaf,
		}}}}}},
	})
	if _, err := DecodeQuery(mustJSON(t, deepOK), catalog, limits); err != nil {
		t.Fatalf("depth 4 should be allowed: %v", err)
	}
	// Depth 5 exceeds the bound.
	deepBad := synQueryBody(map[string]any{
		"where": map[string]any{"and": []any{map[string]any{"and": []any{map[string]any{"and": []any{
			map[string]any{"and": []any{leaf}},
		}}}}}},
	})
	if _, err := DecodeQuery(mustJSON(t, deepBad), catalog, limits); CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("depth 5 should be rejected, got %v", err)
	}
	// 64 leaves allowed across OR groups; 65 rejected.
	leaves := func(n int) map[string]any {
		arr := make([]any, n)
		for i := range arr {
			value := "a" + string(rune('0'+i%10)) + string(rune('a'+i/10))
			arr[i] = map[string]any{"field": "label", "op": "eq", "value": value}
		}
		// Split into groups of 16 to keep each array within maxItems.
		var groups []any
		for i := 0; i < len(arr); i += 16 {
			end := i + 16
			if end > len(arr) {
				end = len(arr)
			}
			groups = append(groups, map[string]any{"or": arr[i:end]})
		}
		return map[string]any{"or": groups}
	}
	ok64 := synQueryBody(map[string]any{"where": leaves(64)})
	if _, err := DecodeQuery(mustJSON(t, ok64), catalog, limits); err != nil {
		t.Fatalf("64 leaves should be allowed: %v", err)
	}
	bad65 := synQueryBody(map[string]any{"where": leaves(65)})
	if _, err := DecodeQuery(mustJSON(t, bad65), catalog, limits); CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("65 leaves should be rejected, got %v", err)
	}
	// Bounded in-values: 1 and 100 allowed; 0 and 101 rejected.
	inValues := func(n int) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = i + 1
		}
		return out
	}
	for _, n := range []int{1, 100} {
		raw := mustJSON(t, synQueryBody(map[string]any{
			"where": map[string]any{"field": "quantity", "op": "in", "value": inValues(n)},
		}))
		if _, err := DecodeQuery(raw, catalog, limits); err != nil {
			t.Errorf("in with %d values should be allowed: %v", n, err)
		}
	}
	for _, n := range []int{0, 101} {
		raw := mustJSON(t, synQueryBody(map[string]any{
			"where": map[string]any{"field": "quantity", "op": "in", "value": inValues(n)},
		}))
		if _, err := DecodeQuery(raw, catalog, limits); CodeOf(err) != CodeInvalidArguments {
			t.Errorf("in with %d values should be rejected, got %v", n, err)
		}
	}
}

func TestDecodeQueryRejectsUnauthorizedAndInjection(t *testing.T) {
	catalog := syntheticCatalog()
	limits := DefaultQueryLimits()
	badWhere := []map[string]any{
		{"field": "id", "op": "eq", "value": "1' OR '1'='1"},
		{"field": "id", "op": "like", "value": "1%"},
		{"field": "id", "op": "eq", "value": "1); DROP TABLE bugs; --"},
		{"field": "id`; DROP TABLE x; --", "op": "eq", "value": "1"},
		{"field": "notes", "op": "eq", "value": "x"},
		{"field": "notes", "op": "prefix", "value": "x"},
		{"field": "notes", "op": "in", "value": []any{"x"}},
		{"field": "notes", "op": "is_null", "value": true},
	}
	for _, w := range badWhere {
		raw := mustJSON(t, synQueryBody(map[string]any{"where": w}))
		if _, err := DecodeQuery(raw, catalog, limits); err == nil {
			t.Errorf("bad where accepted: %+v", w)
		}
	}
	// Raw SQL keys in select/join/order/aggregate positions are rejected.
	raws := []map[string]any{
		synQueryBody(map[string]any{
			"select": []any{map[string]any{"field": "id", "alias": "x"}},
		}),
		synQueryBody(map[string]any{
			"joins": []any{map[string]any{"relation_id": "verified_child", "kind": "inner", "on": "1=1"}},
		}),
		synQueryBody(map[string]any{
			"order_by": []any{map[string]any{"field": "id", "direction": "asc", "sql": "1"}},
		}),
		synQueryBody(map[string]any{"limit": "1"}),
		synQueryBody(map[string]any{"offset": -1}),
		synQueryBody(map[string]any{"select": []any{}}),
	}
	for _, r := range raws {
		if _, err := DecodeQuery(mustJSON(t, r), catalog, limits); err == nil {
			t.Errorf("raw/invalid structure accepted: %+v", r)
		}
	}
	// A predicate object with multiple variants (and + field) is rejected.
	mixed := synQueryBody(map[string]any{
		"where": map[string]any{
			"and":   []any{map[string]any{"field": "id", "op": "eq", "value": "1"}},
			"field": "id", "op": "eq", "value": "1",
		},
	})
	if _, err := DecodeQuery(mustJSON(t, mixed), catalog, limits); CodeOf(err) != CodeInvalidArguments {
		t.Errorf("mixed predicate variants should be rejected, got %v", err)
	}
}

func TestDecodeQueryDispositionDeniedIsNeutral(t *testing.T) {
	catalog := syntheticCatalog()
	limits := DefaultQueryLimits()
	unknown := mustJSON(t, map[string]any{
		"schema_version": 1, "table_id": "does_not_exist", "select": synSelect("id"),
	})
	_, errUnknown := DecodeQuery(unknown, catalog, limits)
	disabled := mustJSON(t, map[string]any{
		"schema_version": 1, "table_id": "disabled_table", "select": synSelect("id"),
	})
	_, errDisabled := DecodeQuery(disabled, catalog, limits)
	if CodeOf(errUnknown) != CodePermissionDenied || CodeOf(errDisabled) != CodePermissionDenied {
		t.Fatalf("unknown/disabled table codes must be neutral PERMISSION_DENIED, got %v / %v",
			errUnknown, errDisabled)
	}
	if errUnknown.Error() != errDisabled.Error() {
		t.Fatalf("unknown vs disabled errors must be indistinguishable: %q vs %q",
			errUnknown.Error(), errDisabled.Error())
	}
}
