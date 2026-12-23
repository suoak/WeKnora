package businessdata

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestHardeningRowPolicyAlwaysFailClosed pins P1-01: any non-empty
// RowPolicyID rejects compile, field use and visibility regardless of the
// legacy RowPolicySupported boolean.
func TestHardeningRowPolicyAlwaysFailClosed(t *testing.T) {
	for _, supported := range []bool{false, true} {
		cat := syntheticCatalog()
		g := syntheticGrant()
		tg := g.Tables["sample_table"]
		tg.RowPolicyID = "synthetic_policy"
		tg.RowPolicySupported = supported
		g.Tables["sample_table"] = tg
		if AuthorizeFieldUse(g, "sample_table", "id", UseProject) {
			t.Fatalf("supported=%v: configured policy must deny field use", supported)
		}
		for _, tbl := range VisibleTables(cat, g) {
			if tbl.TableID == "sample_table" {
				t.Fatalf("supported=%v: configured policy must hide table", supported)
			}
		}
		if got := VisibleFields(cat, g, "sample_table"); len(got) != 0 {
			t.Fatalf("supported=%v: configured policy must hide fields", supported)
		}
		if got := VisibleRelations(cat, g, "sample_table"); len(got) != 0 {
			t.Fatalf("supported=%v: configured policy must hide relations", supported)
		}
		if err := AuthorizeQuery(reviewQuery(t, reviewBase, cat), cat, g); CodeOf(err) != CodePermissionDenied {
			t.Fatalf("supported=%v: authorize must deny, got %v", supported, err)
		}
		compiled, err := Compile(reviewQuery(t, reviewBase, cat), cat, g, DefaultQueryLimits())
		if err == nil || compiled != nil {
			t.Fatalf("supported=%v: compile must deny with no SQL", supported)
		}
		if CodeOf(err) != CodePermissionDenied {
			t.Fatalf("supported=%v: expected PERMISSION_DENIED, got %v", supported, err)
		}
	}
	// Empty RowPolicyID remains usable regardless of the legacy bool value.
	cat := syntheticCatalog()
	g := syntheticGrant()
	if _, err := Compile(reviewQuery(t, reviewBase, cat), cat, g, DefaultQueryLimits()); err != nil {
		t.Fatalf("no row policy should compile: %v", err)
	}
}

// TestHardeningSnapshotBinding fails closed for missing user, source or
// non-positive versions, and retains binding on compiled queries.
func TestHardeningSnapshotBinding(t *testing.T) {
	mutations := []struct {
		name   string
		mutate func(*Catalog, *VerifiedGrant)
	}{
		{"empty user", func(_ *Catalog, g *VerifiedGrant) { g.UserID = "" }},
		{"empty grant source", func(_ *Catalog, g *VerifiedGrant) { g.SourceID = "" }},
		{"empty catalog source", func(c *Catalog, _ *VerifiedGrant) { c.SourceID = "" }},
		{"mismatched source", func(_ *Catalog, g *VerifiedGrant) { g.SourceID = "other-source" }},
		{"catalog version zero", func(c *Catalog, _ *VerifiedGrant) { c.Version = 0 }},
		{"catalog version mismatch", func(_ *Catalog, g *VerifiedGrant) { g.CatalogVersion = 2 }},
		{"grant version zero", func(_ *Catalog, g *VerifiedGrant) { g.GrantVersion = 0 }},
		{"source version zero", func(_ *Catalog, g *VerifiedGrant) { g.SourceVersion = 0 }},
		{"source disabled", func(_ *Catalog, g *VerifiedGrant) { g.SourceEnabled = false }},
		{"empty table grants", func(_ *Catalog, g *VerifiedGrant) { g.Tables = nil }},
	}
	for _, tc := range mutations {
		c := syntheticCatalog()
		g := syntheticGrant()
		tc.mutate(&c, &g)
		q, err := DecodeQuery([]byte(reviewBase), c, DefaultQueryLimits())
		if err != nil {
			continue // e.g. zero catalog version fails decode early
		}
		if err := AuthorizeQuery(q, c, g); CodeOf(err) != CodePermissionDenied {
			t.Errorf("%s: authorize must deny, got %v", tc.name, err)
		}
		if compiled, err := Compile(q, c, g, DefaultQueryLimits()); err == nil || compiled != nil {
			t.Errorf("%s: compile must deny with no SQL", tc.name)
		}
	}
	c := syntheticCatalog()
	g := syntheticGrant()
	cq, err := Compile(reviewQuery(t, reviewBase, c), c, g, DefaultQueryLimits())
	if err != nil {
		t.Fatalf("valid snapshot compile: %v", err)
	}
	snap := cq.Snapshot()
	if snap.UserID != g.UserID || snap.SourceID != g.SourceID ||
		snap.CatalogVersion != g.CatalogVersion || snap.SourceVersion != g.SourceVersion ||
		snap.GrantVersion != g.GrantVersion {
		t.Fatalf("snapshot binding lost: %+v", snap)
	}
	if cq.UserID() != g.UserID || cq.SourceID() != g.SourceID {
		t.Fatalf("compiled identity accessors mismatch")
	}
}

// TestHardeningVisibilityDTOHasNoLeakedMetadata serializes the visibility
// DTOs and asserts physical names, indexes, row estimates and unauthorized
// field ids never appear.
func TestHardeningVisibilityDTOHasNoLeakedMetadata(t *testing.T) {
	cat := syntheticCatalog()
	cat.Tables[0].PhysicalName = "sample_table_physical"
	cat.Tables[0].Fields[0].PhysicalName = "id_physical"
	cat.Tables[0].Fields[1].PhysicalName = "counter_physical"
	for i := range cat.Tables[0].Fields {
		if cat.Tables[0].Fields[i].FieldID == "id" {
			cat.Tables[0].Fields[i].PhysicalName = "id_physical"
		}
		if cat.Tables[0].Fields[i].FieldID == "counter" {
			cat.Tables[0].Fields[i].PhysicalName = "counter_physical"
		}
	}
	cat.Relations[0].Keys = nil // avoid relation path; separate test covers it
	cat.Relations = nil
	g := syntheticGrant()
	tg := g.Tables["sample_table"]
	tg.Actions = TableActions{Discover: true, Schema: true}
	tg.Fields = map[string]FieldGrant{
		"id": {Discover: true, Schema: true},
	}
	g.Tables["sample_table"] = tg

	raw, err := json.Marshal(VisibleTables(cat, g))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, leaked := range []string{
		"sample_table_physical", "id_physical", "counter_physical", "counter",
		"hidden_value", "notes", "estimated", "stable", "index", "PRIMARY",
	} {
		if strings.Contains(text, leaked) {
			t.Fatalf("VisibleTables JSON leaked %q: %s", leaked, text)
		}
	}
	if !strings.Contains(text, `"table_id":"sample_table"`) || !strings.Contains(text, `"field_id":"id"`) {
		t.Fatalf("VisibleTables JSON missing visible entries: %s", text)
	}
	fieldsRaw, err := json.Marshal(VisibleFields(cat, g, "sample_table"))
	if err != nil {
		t.Fatal(err)
	}
	fieldsText := string(fieldsRaw)
	if strings.Contains(fieldsText, "id_physical") || strings.Contains(fieldsText, "counter") {
		t.Fatalf("VisibleFields JSON leaked hidden/physical metadata: %s", fieldsText)
	}
	if len(VisibleFields(cat, g, "sample_table")) != 1 {
		t.Fatalf("expected exactly one schema-visible field")
	}
}

type hardeningReuseSource struct {
	rows [][]byte
	idx  int
	buf  []byte
}

func (s *hardeningReuseSource) Next() bool {
	s.idx++
	if s.idx > len(s.rows) {
		return false
	}
	if s.buf == nil {
		s.buf = make([]byte, len(s.rows[0]))
	}
	copy(s.buf, s.rows[s.idx-1])
	return true
}

func (s *hardeningReuseSource) Row() Row     { return Row{s.buf} }
func (s *hardeningReuseSource) Err() error   { return nil }
func (s *hardeningReuseSource) Close() error { return nil }

func TestHardeningScanDetachesMutableBytesAndAfterClose(t *testing.T) {
	now := time.Now()
	cols := []CompiledColumn{{FieldID: "label", Type: TypeVarchar}}
	src := &hardeningReuseSource{rows: [][]byte{[]byte("a"), []byte("b"), []byte("c")}}
	res, err := ScanRows(context.Background(), NewAttemptBudget(now, 5),
		func() time.Time { return now }, src, cols, 3, 1000)
	if err != nil {
		t.Fatal(err)
	}
	// Mutating the source buffer after Close/call must not change buffered rows.
	src.buf[0] = 'z'
	got := []string{
		string(res.Rows[0][0].([]byte)),
		string(res.Rows[1][0].([]byte)),
		string(res.Rows[2][0].([]byte)),
	}
	if got[0] != "a" || got[1] != "b" || got[2] != "c" {
		t.Fatalf("rows aliased reused source buffer: %v", got)
	}
	// NULL/ints/strings are preserved; unsupported value types fail closed.
	if _, _, err := detachRow(Row{struct{}{}}, cols); err == nil {
		t.Fatalf("unsupported row value type must be rejected")
	}
	nullRow, _, err := detachRow(Row{nil}, cols)
	if err != nil || nullRow[0] != nil {
		t.Fatalf("NULL must be preserved as nil: %v %v", nullRow, err)
	}
}

func TestHardeningScanBufferAndTruncation(t *testing.T) {
	now := time.Now()
	cols := []CompiledColumn{{FieldID: "notes", Type: TypeText}}
	src := &reviewLargeSource{} // 10 rows of 128KiB each
	res, err := ScanRows(context.Background(), NewAttemptBudget(now, 5),
		func() time.Time { return now }, src, cols, 10, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) == 0 || len(res.Rows) >= 10 {
		t.Fatalf("expected partial row buffer, got %d rows", len(res.Rows))
	}
	if !res.Truncated || res.TruncationReason != "byte_limit" || !res.HasMore {
		t.Fatalf("expected byte_limit truncation flags: %+v", res)
	}
	total := 0
	for _, row := range res.Rows {
		total += len(row[0].(string))
	}
	if total > ScanBufferLimit {
		t.Fatalf("buffered %d bytes above scan limit %d", total, ScanBufferLimit)
	}
}

func TestHardeningEncodeCancelAndDeadline(t *testing.T) {
	enc := NewEncoder(MaxRPCBytes)
	cols := queryColumns()
	rows := make([]Row, 80)
	for i := range rows {
		rows[i] = Row{int64(i + 1), "value"}
	}
	res := QueryResult{Columns: cols, Rows: rows, ObservedRows: 80}

	// Pre-canceled context: CANCELED, no bytes.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if raw, err := enc.EncodeQueryResultContext(ctx, AttemptBudget{}, time.Now,
		RequestID{Int: 1}, "qid", 1, cols, res); CodeOf(err) != CodeCanceled || raw != nil {
		t.Fatalf("pre-canceled encode must return CANCELED/nil, got %v/%v", err, raw)
	}
	// Budget expiry mid-encoding: clock advances after the initial check so
	// the loop stops with TIMED_OUT instead of doing unbounded work.
	base := time.Now()
	calls := 0
	clock := func() time.Time {
		calls++
		if calls >= 3 {
			return base.Add(10 * time.Second)
		}
		return base
	}
	budget := NewAttemptBudget(base, 5)
	if raw, err := enc.EncodeQueryResultContext(context.Background(), budget, clock,
		RequestID{Int: 1}, "qid", 1, cols, res); CodeOf(err) != CodeTimedOut || raw != nil {
		t.Fatalf("expired encode must return TIMED_OUT/nil, got %v/%v", err, raw)
	}
	// Expired context deadline: TIMED_OUT.
	expiredCtx, cancel2 := context.WithDeadline(context.Background(), time.Now().Add(-time.Millisecond))
	defer cancel2()
	if _, err := enc.EncodeQueryResultContext(expiredCtx, AttemptBudget{}, time.Now,
		RequestID{Int: 1}, "qid", 1, cols, res); CodeOf(err) != CodeTimedOut {
		t.Fatalf("expired ctx must return TIMED_OUT, got %v", err)
	}
}

func TestHardeningEncoderLiteralAndMutationCaps(t *testing.T) {
	// Struct literal with oversized MaxBytes, then post-construction mutation.
	e := &Encoder{MaxBytes: MaxRPCBytes * 8}
	e.MaxBytes = MaxRPCBytes * 100
	cols := queryColumns()
	res := QueryResult{Columns: cols, Rows: []Row{{"1", strings.Repeat("x", 200000)}}, ObservedRows: 1}
	raw, err := e.EncodeQueryResult(RequestID{Int: 1}, "qid", 1, cols, res)
	if err != nil {
		t.Fatalf("encode with oversize literal: %v", err)
	}
	if len(raw) > MaxRPCBytes {
		t.Fatalf("hard RPC cap bypassed: %d", len(raw))
	}
	// Tightened MaxBytes still respected after mutation confusion.
	tight := NewEncoder(2048)
	if _, err := tight.EncodeQueryResult(RequestID{Int: 1}, "qid", 1, cols, res); err != nil {
		t.Fatalf("tightened encoder may fall back to small error: %v", err)
	}
	// Negative/zero MaxBytes falls back to hard cap, not unlimited.
	z := &Encoder{MaxBytes: 0}
	if _, err := z.EncodeQueryResult(RequestID{Int: 1}, "qid", 1, cols,
		QueryResult{Columns: cols, Rows: []Row{{"1", "ok"}}, ObservedRows: 1}); err != nil {
		t.Fatalf("zero MaxBytes literal: %v", err)
	}
	// AttemptBudget literal/post mutation cannot raise the 5s total.
	now := time.Now()
	b := AttemptBudget{StartedAt: now, Total: 48 * time.Hour}
	if err := b.CheckContext(context.Background(), now.Add(6*time.Second)); CodeOf(err) != CodeTimedOut {
		t.Fatalf("mutated budget must expire at 5s, got %v", err)
	}
	if ms, err := b.ServerTimeoutMillis(now); err != nil || ms != MaxServerTimeoutMS {
		t.Fatalf("mutated budget server timeout must clamp to %d, got %d/%v", MaxServerTimeoutMS, ms, err)
	}
	// write deadline = min(total deadline, now+1s) => now+1s even when the
	// struct literal carries a larger Total.
	if dl := b.WriteDeadline(now, time.Time{}, time.Time{}); !dl.Equal(now.Add(time.Second)) {
		t.Fatalf("mutated budget write deadline must cap at now+1s: %v", dl)
	}
	short := AttemptBudget{StartedAt: now, Total: 400 * time.Millisecond}
	if dl := short.WriteDeadline(now, time.Time{}, time.Time{}); !dl.Equal(now.Add(400 * time.Millisecond)) {
		t.Fatalf("tightened total should bound write deadline: %v", dl)
	}
	// Mutating after construction likewise clamps.
	b.Total = time.Hour
	b.StartedAt = now
	if b.Deadline() != now.Add(MaxAttemptTotal) {
		t.Fatalf("mutated budget deadline must clamp to 5s: %v", b.Deadline())
	}
	if b.Remaining(now.Add(MaxAttemptTotal)) != 0 {
		t.Fatalf("mutated budget Remaining must be zero at 5s")
	}
}

func TestHardeningCompileRevalidatesMutatedAST(t *testing.T) {
	c, g := syntheticCatalog(), syntheticGrant()
	limits := DefaultQueryLimits()
	build := func(raw string) *Query {
		q, err := DecodeQuery([]byte(raw), c, limits)
		if err != nil {
			t.Fatalf("decode fixture: %v", err)
		}
		return q
	}
	// int out of range after decode.
	q := build(`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],` +
		`"where":{"field":"quantity","op":"eq","value":1}}`)
	q.Where.Value.Integer = 1 << 40
	if _, err := Compile(q, c, g, limits); CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("mutated int overflow must be INVALID_ARGUMENTS, got %v", err)
	}
	// Type changed to a different catalog type after decode.
	q = build(`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],` +
		`"where":{"field":"quantity","op":"eq","value":1}}`)
	q.Where.Value.Type = TypeVarchar
	if _, err := Compile(q, c, g, limits); CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("mutated value Type mismatch must be rejected, got %v", err)
	}
	// Invalid UTF-8 and oversize string after decode.
	q = build(`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],` +
		`"where":{"field":"label","op":"eq","value":"ok"}}`)
	q.Where.Value.Str = string([]byte{0xff, 0xfe})
	if _, err := Compile(q, c, g, limits); CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("mutated invalid UTF-8 must be rejected, got %v", err)
	}
	q.Where.Value.Str = strings.Repeat("a", DefaultDSLValueMaxBytes+1)
	if _, err := Compile(q, c, g, limits); CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("mutated oversize string must be rejected, got %v", err)
	}
	// IN list mixed type or duplicate after decode.
	q = build(`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],` +
		`"where":{"field":"quantity","op":"in","value":[1,2]}}`)
	q.Where.InValues[1] = TypedValue{Type: TypeInt, Kind: valueInteger, Integer: 1}
	if _, err := Compile(q, c, g, limits); CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("mutated duplicate IN value must be rejected, got %v", err)
	}
	q = build(`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],` +
		`"where":{"field":"quantity","op":"in","value":[1,2]}}`)
	q.Where.InValues[1].Type = TypeBigInt
	if _, err := Compile(q, c, g, limits); CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("mutated mixed IN value type must be rejected, got %v", err)
	}
	// Decimal out of column precision after decode.
	q = build(`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],` +
		`"where":{"field":"amount","op":"eq","value":"1.00"}}`)
	q.Where.Value.Str = "999999999.99"
	if _, err := Compile(q, c, g, limits); CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("mutated decimal overflow must be rejected, got %v", err)
	}
	// HAVING count value mutated negative.
	q = build(`{"schema_version":1,"table_id":"sample_table","select":[],` +
		`"aggregates":[{"id":"a1","op":"count_rows"}],` +
		`"having":{"aggregate_id":"a1","op":"gte","value":2},` +
		`"order_by":[{"aggregate_id":"a1","direction":"asc"}]}`)
	q.Having.Value.Integer = -5
	if _, err := Compile(q, c, g, limits); CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("mutated negative having count must be rejected, got %v", err)
	}
}

func TestHardeningIndexPrefixAndOrBranches(t *testing.T) {
	table := Table{
		TableID: "composite_table",
		Indexes: []Index{
			{Name: "idx_ab", Columns: []string{"a", "b"}},
			{Name: "idx_c", Columns: []string{"c"}},
		},
	}
	if !table.HasIndexPrefix([]string{"a"}) || !table.HasIndexPrefix([]string{"a", "b"}) {
		t.Fatalf("leftmost prefixes of (a,b) must be supported")
	}
	if table.HasIndexPrefix([]string{"b"}) || table.HasIndexPrefix([]string{"b", "a"}) ||
		table.HasIndexPrefix([]string{"a", "c"}) {
		t.Fatalf("non-leftmost or reordered columns must not be treated as index prefix")
	}
	if table.HasIndexFor([]string{"b"}) {
		t.Fatalf("field set membership must not imply index support")
	}
	if !table.HasIndexFor([]string{"a", "b"}) || !table.HasIndexFor([]string{"a"}) {
		t.Fatalf("valid prefix should be supported")
	}

	cat := syntheticCatalog()
	cat.Tables = append(cat.Tables, Table{
		TableID: "composite_table", PhysicalName: "composite_table",
		Enabled: true, QueryEnabled: true, EstimatedRows: 60000,
		StableSortKey: []string{"id"},
		Indexes:       []Index{{Name: "idx_ab", Columns: []string{"a", "b"}}, {Name: "idx_c", Columns: []string{"c"}}},
		Fields: []Field{
			synField("composite_table", "id", TypeBigInt, false),
			synField("composite_table", "a", TypeInt, false),
			synField("composite_table", "b", TypeInt, false),
			synField("composite_table", "c", TypeInt, false),
		},
	})
	g := syntheticGrant()
	g.Tables["composite_table"] = TableGrant{
		Actions: TableActions{Discover: true, Schema: true, Query: true},
		Fields: map[string]FieldGrant{
			"id": allFieldGrant(), "a": allFieldGrant(), "b": allFieldGrant(), "c": allFieldGrant(),
		},
	}
	compileWhere := func(where map[string]any) error {
		raw := mustJSON(t, map[string]any{
			"schema_version": 1, "table_id": "composite_table",
			"select": []any{map[string]any{"field": "id"}},
			"where":  where,
		})
		q, err := DecodeQuery(raw, cat, DefaultQueryLimits())
		if err != nil {
			return err
		}
		_, err = Compile(q, cat, g, DefaultQueryLimits())
		return err
	}
	// Leftmost prefix allowed, second column alone rejected.
	if err := compileWhere(map[string]any{"field": "a", "op": "eq", "value": 1}); err != nil {
		t.Errorf("leftmost a filter should compile: %v", err)
	}
	errB := compileWhere(map[string]any{"field": "b", "op": "eq", "value": 1})
	if CodeOf(errB) != CodeQueryBudgetExceeded {
		t.Errorf("b alone is not an index prefix and must exceed budget, got %v", errB)
	}
	// OR with one unsupported branch must reject the whole OR.
	orBad := map[string]any{"or": []any{
		map[string]any{"field": "c", "op": "eq", "value": 1},
		map[string]any{"field": "b", "op": "eq", "value": 2},
	}}
	if err := compileWhere(orBad); CodeOf(err) != CodeQueryBudgetExceeded {
		t.Errorf("OR branch with unindexed column must reject, got %v", err)
	}
	orOK := map[string]any{"or": []any{
		map[string]any{"field": "a", "op": "eq", "value": 1},
		map[string]any{"field": "c", "op": "eq", "value": 2},
	}}
	if err := compileWhere(orOK); err != nil {
		t.Errorf("OR with each branch indexed should compile: %v", err)
	}
}

func TestHardeningQueryLimitsLiteralCannotExpand(t *testing.T) {
	cat := syntheticCatalog()
	limits := QueryLimits{
		MaxRequestBytes: 1 << 30, MaxDepth: 1000, MaxLeaves: 1000, MaxValueBytes: 1 << 20,
		MaxSelect: 1000, MaxJoins: 1000, MaxGroupBy: 1000, MaxAggregates: 1000,
		MaxOrderBy: 1000, MaxInValues: 1000, MaxLimit: 100000, MaxOffset: 1 << 30,
	}
	q, err := DecodeQuery([]byte(reviewBase), cat, limits)
	if err != nil {
		t.Fatalf("normal query with literal limits: %v", err)
	}
	if q.Offset != 0 || q.Limit != 2 {
		t.Fatalf("unexpected decoded query")
	}
	// Limit above the contract 1000 must still be rejected despite literal.
	over := `{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],"limit":5000}`
	if _, err := DecodeQuery([]byte(over), cat, limits); CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("literal-expanded limit must not be accepted, got %v", err)
	}
	// Oversized request above 64KiB must still be rejected.
	big := strings.Repeat("a", DefaultRequestMaxBytes+1)
	raw := `{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],` +
		`"where":{"field":"label","op":"eq","value":"` + big + `"}}`
	if _, err := DecodeQuery([]byte(raw), cat, limits); CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("literal-expanded request size must not be accepted, got %v", err)
	}
	// Aggregates over the contract count are rejected.
	manyAggs := make([]any, 9)
	for i := range manyAggs {
		manyAggs[i] = map[string]any{"id": "a" + string(rune('1'+i)), "op": "count_rows"}
	}
	rawAgg := mustJSON(t, map[string]any{
		"schema_version": 1, "table_id": "sample_table", "select": []any{},
		"aggregates": manyAggs, "order_by": []any{map[string]any{"aggregate_id": "a1", "direction": "asc"}},
	})
	if _, err := DecodeQuery(rawAgg, cat, limits); CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("literal-expanded aggregate count must be rejected, got %v", err)
	}
}

func TestHardeningZeroRowByteTruncation(t *testing.T) {
	// A column that encodes larger than the whole RPC budget with zero rows
	// fitting: rows list must be empty, truncated byte_limit, has_more true.
	enc := NewEncoder(MaxRPCBytes)
	cols := queryColumns()
	rows := []Row{{"1", strings.Repeat("v", 300000)}}
	raw, err := enc.EncodeQueryResult(RequestID{Int: 1}, "qid", 1, cols,
		QueryResult{Columns: cols, Rows: rows, ObservedRows: 1})
	if err != nil {
		t.Fatal(err)
	}
	_, payload := decodeEnvelope(t, raw)
	if payload["row_count"].(json.Number).String() != "0" || payload["truncated"] != true ||
		payload["truncation_reason"] != "byte_limit" || payload["has_more"] != true {
		t.Fatalf("expected zero-row byte_limit: %v", payload)
	}
	if out, ok := payload["rows"].([]any); !ok || len(out) != 0 {
		t.Fatalf("rows must be empty array: %v", payload["rows"])
	}
	if payload["result_bytes"].(json.Number).String() != strconvItoa(len(raw)) {
		t.Fatalf("result_bytes mismatch on zero-row truncation")
	}
}

func TestHardeningKeysetVerification(t *testing.T) {
	cat := syntheticCatalog()
	table, _ := cat.Table("child_table")
	key, ok := table.KeysetKey()
	if !ok || len(key) != 2 || key[0].FieldID != "pair_a" || key[1].FieldID != "pair_b" {
		t.Fatalf("binary keyset key mismatch: %+v %v", key, ok)
	}
	cols := []CompiledColumn{
		{FieldID: "pair_a", Type: TypeBigInt, Encoding: EncodingString},
		{FieldID: "pair_b", Type: TypeBigInt, Encoding: EncodingString},
	}
	res := QueryResult{Rows: []Row{{"1", "2"}, {"3", "4"}}}
	cursor := KeysetCursor(table, cols, res)
	if len(cursor) != 2 || cursor[0] != "3" || cursor[1] != "4" {
		t.Fatalf("unexpected keyset cursor: %#v", cursor)
	}
	if got := KeysetCursor(table, cols, QueryResult{}); got != nil {
		t.Fatalf("empty result must yield nil cursor")
	}
	// Reordered primary key invalidates keyset paging.
	bad := table
	bad.PrimaryKey = []string{"pair_b", "pair_a"}
	if _, ok := bad.KeysetKey(); ok {
		t.Fatalf("reordered primary key must not be a keyset key")
	}
	bad2 := table
	bad2.PrimaryKey = nil
	if _, ok := bad2.KeysetKey(); ok {
		t.Fatalf("missing primary key must not be a keyset key")
	}
}

func TestHardeningErrorTextNeverLeaksInternalDetails(t *testing.T) {
	// Driver-style errors carry no internal text through fixed-code mapping.
	foreign := errors.New("driver: access denied for user secret@10.0.0.1")
	be := WithQueryID(foreign, "11111111-2222-3333-4444-555555555555")
	if be.Code != CodeInvalidArguments {
		t.Fatalf("foreign error must normalize to INVALID_ARGUMENTS, got %s", be.Code)
	}
	if strings.Contains(be.Error(), "secret") || strings.Contains(be.Error(), "10.0.0.1") {
		t.Fatalf("foreign error text leaked: %q", be.Error())
	}
}
