package businessdata

import (
	"strings"
	"testing"
)

func TestCompileBasicSelectTemplateAndBinds(t *testing.T) {
	cq := mustCompile(t, mustJSON(t, sampleQuery(nil)))
	tmpl := cq.SQLTemplate()
	if tmpl != "SELECT t0.`id` FROM `sample_table` AS t0 ORDER BY t0.`id` ASC LIMIT ? OFFSET ?" {
		t.Fatalf("unexpected template: %s", tmpl)
	}
	if !strings.HasPrefix(cq.ExplainTemplate(), "EXPLAIN FORMAT=JSON SELECT ") {
		t.Fatalf("unexpected explain template: %s", cq.ExplainTemplate())
	}
	if strings.Contains(cq.ExplainTemplate(), "ANALYZE") {
		t.Fatalf("EXPLAIN must not be ANALYZE")
	}
	binds := cq.BindArgs()
	if len(binds) != 2 || binds[0] != 100 || binds[1] != 0 {
		t.Fatalf("unexpected binds: %#v", binds)
	}
	ph, nb := cq.BindPlaceholderCount()
	if ph != 2 || nb != 2 {
		t.Fatalf("placeholder/bind mismatch: %d/%d", ph, nb)
	}
	cols := cq.Columns()
	if len(cols) != 1 || cols[0].FieldID != "id" ||
		cols[0].Type != TypeBigInt || cols[0].Encoding != EncodingString {
		t.Fatalf("unexpected columns: %+v", cols)
	}
	cat, src, grant := cq.Versions()
	if cat != 1 || src != 3 || grant != 7 {
		t.Fatalf("unexpected versions: %d/%d/%d", cat, src, grant)
	}
	if key := cq.StableSortKey(); len(key) != 1 || key[0] != "id" {
		t.Fatalf("unexpected stable key: %v", key)
	}
}

func TestCompileWhereBindingOrderAndInjectionSafety(t *testing.T) {
	req := sampleQuery(map[string]any{
		"where": map[string]any{
			"and": []any{
				map[string]any{"field": "id", "op": "eq", "value": "9007199254740993"},
				map[string]any{"or": []any{
					map[string]any{"field": "counter", "op": "gte", "value": "18446744073709551615"},
					map[string]any{"field": "amount", "op": "eq", "value": "123.40"},
				}},
				map[string]any{"field": "quantity", "op": "in", "value": []any{1, 2, 3}},
				map[string]any{"field": "label", "op": "prefix", "value": "50%_off<script>'\"--"},
				map[string]any{"field": "ratio", "op": "lt", "value": 1.5},
				map[string]any{"field": "created_at", "op": "is_not_null"},
			},
		},
		"limit":  5,
		"offset": 10,
	})
	cq := mustCompile(t, mustJSON(t, req))
	tmpl := cq.SQLTemplate()
	// Values must never appear in the template; identifiers are quoted from
	// the trusted catalog only.
	forbiddenTokens := []string{
		"9007199254740993", "123.40", "50%_off", "<script>", "script", "--", "18446744073709551615",
	}
	for _, forbidden := range forbiddenTokens {
		if strings.Contains(tmpl, forbidden) {
			t.Fatalf("template leaked value %q: %s", forbidden, tmpl)
		}
	}
	wantCols := []string{
		"t0.`id`", "t0.`counter`", "t0.`amount`", "t0.`quantity`",
		"t0.`label`", "t0.`ratio`", "t0.`created_at`",
	}
	for _, col := range wantCols {
		if !strings.Contains(tmpl, col) {
			t.Errorf("template missing quoted column %s: %s", col, tmpl)
		}
	}
	// Binding order must follow traversal: eq id, gte counter, eq amount,
	// in values, prefix LIKE pattern, ratio, then LIMIT/OFFSET.
	binds := cq.BindArgs()
	want := []any{
		"9007199254740993",
		"18446744073709551615",
		"123.40",
		int64(1), int64(2), int64(3),
		"50\\%\\_off<script>'\"--%",
		1.5,
		5, 10,
	}
	if len(binds) != len(want) {
		t.Fatalf("bind count %d, want %d: %#v", len(binds), len(want), binds)
	}
	for i := range want {
		if binds[i] != want[i] {
			t.Errorf("bind[%d] = %#v, want %#v", i, binds[i], want[i])
		}
	}
	if !strings.Contains(tmpl, "LIKE ? ESCAPE '\\\\'") {
		t.Fatalf("prefix must use LIKE ? with explicit escape clause: %s", tmpl)
	}
	if !strings.Contains(tmpl, "t0.`created_at` IS NOT NULL") {
		t.Fatalf("is_not_null missing: %s", tmpl)
	}
	if strings.Contains(tmpl, "DROP") || strings.Contains(tmpl, "UNION") {
		t.Fatalf("forbidden keyword in template")
	}
}

func TestCompileTwoKeyStableSortAndImplicitOrderACL(t *testing.T) {
	cat := syntheticCatalog()
	grant := syntheticGrant()
	raw := mustJSON(t, map[string]any{
		"schema_version": 1, "table_id": "child_table",
		"select": []any{map[string]any{"field": "pair_a"}},
		"order_by": []any{
			map[string]any{"field": "pair_b", "direction": "desc"},
		},
	})
	// User order must be a prefix of the binary stable key: pair_b alone is
	// not a prefix.
	q, err := DecodeQuery(raw, cat, DefaultQueryLimits())
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, err := Compile(q, cat, grant, DefaultQueryLimits()); CodeOf(err) != CodePermissionDenied {
		t.Fatalf("non-prefix order must be denied, got %v", err)
	}
	// Prefix order pair_a DESC, then implicit pair_b ASC.
	rawOK := mustJSON(t, map[string]any{
		"schema_version": 1, "table_id": "child_table",
		"select": []any{map[string]any{"field": "pair_a"}},
		"order_by": []any{
			map[string]any{"field": "pair_a", "direction": "desc"},
		},
	})
	cq := mustCompile(t, rawOK)
	tmpl := cq.SQLTemplate()
	if !strings.Contains(tmpl, "ORDER BY t0.`pair_a` DESC, t0.`pair_b` ASC LIMIT ? OFFSET ?") {
		t.Fatalf("unexpected two-key order: %s", tmpl)
	}
	implicit := cq.ImplicitOrder()
	if len(implicit) != 1 || implicit[0].Field.FieldID != "pair_b" || implicit[0].Direction != "asc" {
		t.Fatalf("unexpected implicit order: %+v", implicit)
	}
	// Revoking order on the internally appended key column must fail even
	// though user order only mentions pair_a.
	g2 := syntheticGrant()
	fg := g2.Tables["child_table"].Fields["pair_b"]
	fg.Order = false
	g2.Tables["child_table"].Fields["pair_b"] = fg
	q2, err := DecodeQuery(rawOK, cat, DefaultQueryLimits())
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, err := Compile(q2, cat, g2, DefaultQueryLimits()); CodeOf(err) != CodePermissionDenied {
		t.Fatalf("missing order ACL on implicit key must deny, got %v", err)
	}
	// Also with no user order at all.
	rawNoOrder := mustJSON(t, map[string]any{
		"schema_version": 1, "table_id": "child_table",
		"select": []any{map[string]any{"field": "pair_a"}},
	})
	q3, err := DecodeQuery(rawNoOrder, cat, DefaultQueryLimits())
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, err := Compile(q3, cat, g2, DefaultQueryLimits()); CodeOf(err) != CodePermissionDenied {
		t.Fatalf("missing order ACL on auto_order must deny, got %v", err)
	}
}

func TestCompileNullableKeyTableIsRejected(t *testing.T) {
	cat := syntheticCatalog()
	good := syntheticGrant()
	good.Tables["nullable_key_table"] = TableGrant{
		Actions: TableActions{Discover: true, Schema: true, Query: true},
		Fields: map[string]FieldGrant{
			"id": allFieldGrant(),
		},
	}
	raw := mustJSON(t, map[string]any{
		"schema_version": 1, "table_id": "nullable_key_table",
		"select": []any{map[string]any{"field": "id"}},
	})
	q, err := DecodeQuery(raw, cat, DefaultQueryLimits())
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, err := Compile(q, cat, good, DefaultQueryLimits()); CodeOf(err) != CodePermissionDenied {
		t.Fatalf("nullable stable key must not be usable, got %v", err)
	}
}

func TestCompileAggregatesAndVerifiedLimits(t *testing.T) {
	cat := syntheticCatalog()
	grant := syntheticGrant()

	makeQ := func(body map[string]any) *Query {
		body["schema_version"] = 1
		body["table_id"] = "sample_table"
		q, err := DecodeQuery(mustJSON(t, body), cat, DefaultQueryLimits())
		if err != nil {
			t.Fatalf("decode aggregate query: %v", err)
		}
		return q
	}

	// Descriptive count_rows / count / min / max are permitted with ACLs.
	q := makeQ(map[string]any{
		"select":   []any{map[string]any{"field": "label"}},
		"group_by": []any{"label"},
		"aggregates": []any{
			map[string]any{"id": "a1", "op": "count_rows"},
			map[string]any{"id": "a2", "op": "count", "field": "id"},
			map[string]any{"id": "a3", "op": "min", "field": "id"},
			map[string]any{"id": "a4", "op": "max", "field": "amount"},
		},
		"having": map[string]any{"aggregate_id": "a1", "op": "gte", "value": 2},
		"order_by": []any{
			map[string]any{"aggregate_id": "a1", "direction": "desc"},
		},
	})
	cq, err := Compile(q, cat, grant, DefaultQueryLimits())
	if err != nil {
		t.Fatalf("compile aggregate query: %v", err)
	}
	tmpl := cq.SQLTemplate()
	wants := []string{
		"t0.`label`", "COUNT(*)", "COUNT(t0.`id`)", "MIN(t0.`id`)", "MAX(t0.`amount`)",
		"GROUP BY t0.`label`", "HAVING COUNT(*) >= ?", "ORDER BY COUNT(*) DESC", "LIMIT ? OFFSET ?",
	}
	for _, want := range wants {
		if !strings.Contains(tmpl, want) {
			t.Errorf("aggregate template missing %q: %s", want, tmpl)
		}
	}
	binds := cq.BindArgs()
	// HAVING aggregate value is bound first, then limit/offset.
	if len(binds) != 3 || binds[0] != int64(2) || binds[1] != 100 || binds[2] != 0 {
		t.Fatalf("unexpected aggregate binds: %#v", binds)
	}

	// min/max without project permission must be rejected at compile.
	g2 := syntheticGrant()
	fg := g2.Tables["sample_table"].Fields["hidden_value"]
	fg.AggregateOp = map[string]bool{"min": true}
	g2.Tables["sample_table"].Fields["hidden_value"] = fg
	qMin := makeQ(map[string]any{
		"select":     []any{},
		"aggregates": []any{map[string]any{"id": "a1", "op": "min", "field": "hidden_value"}},
		"order_by":   []any{map[string]any{"aggregate_id": "a1", "direction": "asc"}},
	})
	if _, err := Compile(qMin, cat, g2, DefaultQueryLimits()); CodeOf(err) != CodePermissionDenied {
		t.Fatalf("min without project must be denied, got %v", err)
	}

	// Business metrics (sum/avg/count_distinct) are unverified in P0.
	for _, op := range []string{"sum", "avg", "count_distinct"} {
		qm := makeQ(map[string]any{
			"select":     []any{},
			"aggregates": []any{map[string]any{"id": "a1", "op": op, "field": "amount"}},
			"order_by":   []any{map[string]any{"aggregate_id": "a1", "direction": "asc"}},
		})
		if _, err := Compile(qm, cat, grant, DefaultQueryLimits()); CodeOf(err) != CodeMetricUnverified {
			t.Fatalf("%s must fail METRIC_UNVERIFIED, got %v", op, err)
		}
	}

	// count_rows requires its independent table action.
	g3 := syntheticGrant()
	tg := g3.Tables["sample_table"]
	tg.Actions.CountRows = false
	g3.Tables["sample_table"] = tg
	qCount := makeQ(map[string]any{
		"select":     []any{},
		"aggregates": []any{map[string]any{"id": "a1", "op": "count_rows"}},
		"order_by":   []any{map[string]any{"aggregate_id": "a1", "direction": "asc"}},
	})
	if _, err := Compile(qCount, cat, g3, DefaultQueryLimits()); CodeOf(err) != CodePermissionDenied {
		t.Fatalf("count_rows without action must be denied, got %v", err)
	}
}

func TestCompileJoinRelations(t *testing.T) {
	cat := syntheticCatalog()
	grant := syntheticGrant()
	limits := DefaultQueryLimits()

	// Unverified relation rejected at decode.
	rawUnverified := mustJSON(t, map[string]any{
		"schema_version": 1, "table_id": "sample_table",
		"select": []any{map[string]any{"field": "id"}},
		"joins":  []any{map[string]any{"relation_id": "unverified_child", "kind": "left"}},
	})
	if _, err := DecodeQuery(rawUnverified, cat, limits); CodeOf(err) != CodeRelationUnverified {
		t.Fatalf("unverified relation must be rejected, got %v", err)
	}

	// Unknown relation rejected as unverified (neutral).
	rawUnknown := mustJSON(t, map[string]any{
		"schema_version": 1, "table_id": "sample_table",
		"select": []any{map[string]any{"field": "id"}},
		"joins":  []any{map[string]any{"relation_id": "does_not_exist", "kind": "inner"}},
	})
	if _, err := DecodeQuery(rawUnknown, cat, limits); CodeOf(err) != CodeRelationUnverified {
		t.Fatalf("unknown relation must be rejected, got %v", err)
	}

	// Approved synthetic relation compiles with both sides' key permissions.
	rawJoin := mustJSON(t, map[string]any{
		"schema_version": 1, "table_id": "sample_table",
		"select": []any{
			map[string]any{"field": "id"},
			map[string]any{"field": "verified_child.pair_a"},
			map[string]any{"field": "verified_child.note"},
		},
		"where": map[string]any{
			"and": []any{
				map[string]any{"field": "verified_child.parent_id", "op": "eq", "value": "42"},
				map[string]any{"field": "verified_child.note", "op": "is_null"},
			},
		},
		"joins": []any{map[string]any{"relation_id": "verified_child", "kind": "left"}},
	})
	q, err := DecodeQuery(rawJoin, cat, limits)
	if err != nil {
		t.Fatalf("decode join: %v", err)
	}
	cq, err := Compile(q, cat, grant, limits)
	if err != nil {
		t.Fatalf("compile join: %v", err)
	}
	tmpl := cq.SQLTemplate()
	want := "LEFT JOIN `child_table` AS r_verified_child ON (t0.`id` = r_verified_child.`parent_id`)"
	if !strings.Contains(tmpl, want) {
		t.Fatalf("join clause missing: %s", tmpl)
	}
	if !strings.Contains(tmpl, "r_verified_child.`pair_a`") ||
		!strings.Contains(tmpl, "r_verified_child.`parent_id` = ?") {
		t.Fatalf("join columns missing: %s", tmpl)
	}
	if strings.Contains(tmpl, "42") || strings.Contains(tmpl, "parent_id` = 42") {
		t.Fatalf("join value leaked into template: %s", tmpl)
	}
	binds := cq.BindArgs()
	if len(binds) != 3 || binds[0] != "42" || binds[1] != 100 || binds[2] != 0 {
		t.Fatalf("unexpected join binds: %#v", binds)
	}
	// Join-side field lacking join ACL on either key must fail.
	gMissing := syntheticGrant()
	fg := gMissing.Tables["child_table"].Fields["parent_id"]
	fg.Join = false
	gMissing.Tables["child_table"].Fields["parent_id"] = fg
	q2, err := DecodeQuery(rawJoin, cat, limits)
	if err != nil {
		t.Fatalf("decode join: %v", err)
	}
	if _, err := Compile(q2, cat, gMissing, limits); CodeOf(err) != CodePermissionDenied {
		t.Fatalf("join key without join ACL must be denied, got %v", err)
	}
	// Qualified field referencing a relation not selected must fail.
	rawUnselected := mustJSON(t, map[string]any{
		"schema_version": 1, "table_id": "sample_table",
		"select": []any{map[string]any{"field": "id"}, map[string]any{"field": "verified_child.pair_a"}},
	})
	if _, err := DecodeQuery(rawUnselected, cat, limits); CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("unselected relation qualifier must fail, got %v", err)
	}
}

func TestCompileACLPerPosition(t *testing.T) {
	cat := syntheticCatalog()
	base := syntheticGrant()
	limits := DefaultQueryLimits()

	// Each scenario derives a valid request, then revokes exactly one
	// permission and verifies compile refuses with PERMISSION_DENIED.
	cases := []struct {
		name   string
		req    map[string]any
		mutate func(*VerifiedGrant)
	}{
		{
			"select project",
			sampleQuery(nil),
			func(g *VerifiedGrant) {
				fg := g.Tables["sample_table"].Fields["id"]
				fg.Project = false
				g.Tables["sample_table"].Fields["id"] = fg
			},
		},
		{
			"where filter",
			sampleQuery(map[string]any{"where": map[string]any{"field": "label", "op": "eq", "value": "x"}}),
			func(g *VerifiedGrant) {
				fg := g.Tables["sample_table"].Fields["label"]
				fg.Filter = false
				g.Tables["sample_table"].Fields["label"] = fg
			},
		},
		{
			"prefix filter",
			sampleQuery(map[string]any{"where": map[string]any{"field": "label", "op": "prefix", "value": "ab"}}),
			func(g *VerifiedGrant) {
				fg := g.Tables["sample_table"].Fields["label"]
				fg.Filter = false
				g.Tables["sample_table"].Fields["label"] = fg
			},
		},
		{
			"in filter",
			sampleQuery(map[string]any{"where": map[string]any{"field": "quantity", "op": "in", "value": []any{1, 2}}}),
			func(g *VerifiedGrant) {
				fg := g.Tables["sample_table"].Fields["quantity"]
				fg.Filter = false
				g.Tables["sample_table"].Fields["quantity"] = fg
			},
		},
		{
			"is_null filter",
			sampleQuery(map[string]any{"where": map[string]any{"field": "notes", "op": "is_null"}}),
			func(g *VerifiedGrant) {
				fg := g.Tables["sample_table"].Fields["notes"]
				fg.Filter = false
				g.Tables["sample_table"].Fields["notes"] = fg
			},
		},
		{
			"order explicit",
			sampleQuery(map[string]any{"order_by": []any{map[string]any{"field": "id", "direction": "desc"}}}),
			func(g *VerifiedGrant) {
				fg := g.Tables["sample_table"].Fields["id"]
				fg.Order = false
				g.Tables["sample_table"].Fields["id"] = fg
			},
		},
		{
			"group",
			sampleQuery(map[string]any{
				"select":     []any{map[string]any{"field": "label"}},
				"group_by":   []any{"label"},
				"aggregates": []any{map[string]any{"id": "a1", "op": "count_rows"}},
				"order_by":   []any{map[string]any{"aggregate_id": "a1", "direction": "asc"}},
			}),
			func(g *VerifiedGrant) {
				fg := g.Tables["sample_table"].Fields["label"]
				fg.Group = false
				g.Tables["sample_table"].Fields["label"] = fg
			},
		},
		{
			"aggregate op",
			sampleQuery(map[string]any{
				"select":     []any{},
				"aggregates": []any{map[string]any{"id": "a1", "op": "max", "field": "amount"}},
				"order_by":   []any{map[string]any{"aggregate_id": "a1", "direction": "asc"}},
			}),
			func(g *VerifiedGrant) {
				fg := g.Tables["sample_table"].Fields["amount"]
				fg.AggregateOp = nil
				g.Tables["sample_table"].Fields["amount"] = fg
			},
		},
		{
			"table query",
			sampleQuery(nil),
			func(g *VerifiedGrant) {
				tg := g.Tables["sample_table"]
				tg.Actions.Query = false
				g.Tables["sample_table"] = tg
			},
		},
	}
	for _, tc := range cases {
		q, err := DecodeQuery(mustJSON(t, tc.req), cat, limits)
		if err != nil {
			t.Fatalf("%s: decode failed: %v", tc.name, err)
		}
		if err := AuthorizeQuery(q, cat, base); err != nil {
			t.Fatalf("%s: baseline authorize failed: %v", tc.name, err)
		}
		g := syntheticGrant()
		tc.mutate(&g)
		if err := AuthorizeQuery(q, cat, g); CodeOf(err) != CodePermissionDenied {
			t.Errorf("%s: authorize should deny, got %v", tc.name, err)
		}
		if _, err := Compile(q, cat, g, limits); CodeOf(err) != CodePermissionDenied {
			t.Errorf("%s: compile should deny, got %v", tc.name, err)
		}
	}
}

func TestCompileSourceDisabledAndRetiredVersionsFailClosed(t *testing.T) {
	cat := syntheticCatalog()
	limits := DefaultQueryLimits()
	q, err := DecodeQuery(mustJSON(t, sampleQuery(nil)), cat, limits)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	// Disabled source.
	g := syntheticGrant()
	g.SourceEnabled = false
	if err := AuthorizeQuery(q, cat, g); CodeOf(err) != CodePermissionDenied {
		t.Fatalf("disabled source authorize must deny, got %v", err)
	}
	if _, err := Compile(q, cat, g, limits); CodeOf(err) != CodePermissionDenied {
		t.Fatalf("disabled source compile must deny, got %v", err)
	}
	// Catalog version mismatch.
	g2 := syntheticGrant()
	g2.CatalogVersion = 2
	if err := AuthorizeQuery(q, cat, g2); CodeOf(err) != CodePermissionDenied {
		t.Fatalf("version mismatch authorize must deny, got %v", err)
	}
	// Schema version mismatch at decode.
	req := sampleQuery(nil)
	req["schema_version"] = 2
	if _, err := DecodeQuery(mustJSON(t, req), cat, limits); CodeOf(err) != CodeSchemaChanged {
		t.Fatalf("schema mismatch must be SCHEMA_CHANGED, got %v", err)
	}
	// Empty catalog rejects everything neutrally.
	empty := Catalog{Version: 1}
	if _, err := DecodeQuery(mustJSON(t, sampleQuery(nil)), empty, limits); CodeOf(err) != CodePermissionDenied {
		t.Fatalf("empty catalog must deny, got %v", err)
	}
	// Unauthenticated-like nil/empty grant rejects.
	if _, err := Compile(q, cat, VerifiedGrant{CatalogVersion: 1}, limits); CodeOf(err) != CodePermissionDenied {
		t.Fatalf("empty grant must deny, got %v", err)
	}
}

func TestCompileBudgetConservativeThresholds(t *testing.T) {
	cat := syntheticCatalog()
	grant := syntheticGrant()
	limits := DefaultQueryLimits()

	compileFor := func(tableID string, body map[string]any, g VerifiedGrant) error {
		body["schema_version"] = 1
		body["table_id"] = tableID
		q, err := DecodeQuery(mustJSON(t, body), cat, limits)
		if err != nil {
			return err
		}
		_, err = Compile(q, cat, g, limits)
		return err
	}

	// large_table (60000 estimated): unindexed filter rejected; indexed
	// filter (label is indexed) allowed. id is PK indexed.
	if err := compileFor("large_table", map[string]any{
		"select": []any{map[string]any{"field": "id"}},
		"where":  map[string]any{"field": "id", "op": "eq", "value": "1"},
	}, grant); err != nil {
		t.Errorf("indexed filter on large table should compile: %v", err)
	}
	if err := compileFor("large_table", map[string]any{
		"select": []any{map[string]any{"field": "id"}},
		"where":  map[string]any{"field": "label", "op": "eq", "value": "x"},
	}, grant); err != nil {
		t.Errorf("indexed label filter on large table should compile: %v", err)
	}
	// Unknown-size table: a filter backed by a verified index prefix may
	// compile, but the trusted executor must still reject it when the
	// EXPLAIN preflight cannot bound an estimate; an unindexed filter is
	// always over budget.
	if err := compileFor("unknown_size_table", map[string]any{
		"select": []any{map[string]any{"field": "id"}},
		"where":  map[string]any{"field": "label", "op": "eq", "value": "x"},
	}, grant); err != nil {
		t.Errorf("indexed filter on unknown-size table is statically allowed: %v", err)
	}
	gNoIndex := syntheticGrant()
	tg := gNoIndex.Tables["unknown_size_table"]
	tg.RowPolicyID = ""
	gNoIndex.Tables["unknown_size_table"] = tg
	catNoIdx := syntheticCatalog()
	for i := range catNoIdx.Tables {
		if catNoIdx.Tables[i].TableID == "unknown_size_table" {
			catNoIdx.Tables[i].Indexes = nil
		}
	}
	body := map[string]any{
		"schema_version": 1, "table_id": "unknown_size_table",
		"select": []any{map[string]any{"field": "id"}},
		"where":  map[string]any{"field": "label", "op": "eq", "value": "x"},
	}
	q, err := DecodeQuery(mustJSON(t, body), catNoIdx, limits)
	if err != nil {
		t.Fatalf("decode unknown-size: %v", err)
	}
	if _, err := Compile(q, catNoIdx, gNoIndex, limits); CodeOf(err) != CodeQueryBudgetExceeded {
		t.Errorf("unindexed filter on unknown-size table must exceed budget, got %v", err)
	}
	// mid_table (15000): aggregates allowed (<=20000).
	if err := compileFor("mid_table", map[string]any{
		"select":     []any{},
		"aggregates": []any{map[string]any{"id": "a1", "op": "count_rows"}},
		"order_by":   []any{map[string]any{"aggregate_id": "a1", "direction": "asc"}},
	}, grant); err != nil {
		t.Errorf("aggregate on mid table should compile: %v", err)
	}
	// large_table (60000 > 20000): aggregates rejected.
	if err := compileFor("large_table", map[string]any{
		"select":     []any{},
		"aggregates": []any{map[string]any{"id": "a1", "op": "count_rows"}},
		"order_by":   []any{map[string]any{"aggregate_id": "a1", "direction": "asc"}},
	}, grant); CodeOf(err) != CodeQueryBudgetExceeded {
		t.Errorf("aggregate on large table must exceed budget, got %v", err)
	}
	// unknown_size_table aggregate rejected.
	if err := compileFor("unknown_size_table", map[string]any{
		"select":     []any{},
		"aggregates": []any{map[string]any{"id": "a1", "op": "count_rows"}},
		"order_by":   []any{map[string]any{"aggregate_id": "a1", "direction": "asc"}},
	}, grant); CodeOf(err) != CodeQueryBudgetExceeded {
		t.Errorf("aggregate on unknown-size table must exceed budget, got %v", err)
	}
	// TEXT/LONGTEXT operations are restricted to explicit project or null
	// checks; order, group, filter, aggregates are all rejected.
	idSelect := []any{map[string]any{"field": "id"}}
	textOps := []map[string]any{
		{"select": idSelect, "where": map[string]any{"field": "notes", "op": "prefix", "value": "a"}},
		{"select": idSelect, "where": map[string]any{"field": "notes", "op": "in", "value": []any{"a"}}},
		{"select": idSelect, "order_by": []any{map[string]any{"field": "notes", "direction": "asc"}}},
		{"select": []any{map[string]any{"field": "notes"}}, "group_by": []any{"notes"}},
		{
			"select":     []any{},
			"aggregates": []any{map[string]any{"id": "a1", "op": "count", "field": "notes"}},
			"order_by":   []any{map[string]any{"aggregate_id": "a1", "direction": "asc"}},
		},
	}
	for i, body := range textOps {
		if err := compileFor("sample_table", body, grant); CodeOf(err) != CodeQueryBudgetExceeded {
			t.Errorf("text op %d must be budget-rejected, got %v", i, err)
		}
	}
	// Explicit project and is_null/is_not_null on text remain available.
	if err := compileFor("sample_table", map[string]any{
		"select": []any{map[string]any{"field": "id"}, map[string]any{"field": "notes"}},
		"where":  map[string]any{"field": "notes", "op": "is_null"},
	}, grant); err != nil {
		t.Errorf("text explicit project/null check should compile: %v", err)
	}
}
