package businessdata

// Review counterexamples from the independent PR650 review (head
// ce00fbc14aced64f7157f1a3e4e7503ca0042924) are covered by formal behavior
// tests below. They pin each finding:
//   - P1-01 row policy configured -> always fail closed (no bool override)
//   - P1-02 unbound grant/source/version snapshot -> fail closed
//   - P1-03 visibility helpers -> strict DTOs, no hidden fields/physical names
//   - P1-04 ScanRows -> deep-detached []byte values
//   - P1-05 ScanRows -> cumulative byte bound, truncated flags
//   - P1-06 AttemptBudget/Encoder literal or mutated hard cap -> cannot expand
//   - P2-01 failure RPC -> MCP result isError=true
//   - P2-02 Compile revalidates mutated AST TypedValue ranges
//   - P2-03 HasIndexFor -> leftmost index prefix, not set membership

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func reviewQuery(t *testing.T, raw string, c Catalog) *Query {
	t.Helper()
	q, err := DecodeQuery([]byte(raw), c, DefaultQueryLimits())
	if err != nil {
		t.Fatal(err)
	}
	return q
}

const reviewBase = `{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],"limit":2}`

func TestReviewRowPolicyMustNotCompileWithoutPredicate(t *testing.T) {
	c, g := syntheticCatalog(), syntheticGrant()
	c.SourceID = g.SourceID
	tg := g.Tables["sample_table"]
	tg.RowPolicyID, tg.RowPolicySupported = "synthetic_user_scope", true
	g.Tables["sample_table"] = tg
	compiled, err := Compile(reviewQuery(t, reviewBase, c), c, g, DefaultQueryLimits())
	if err == nil {
		t.Fatalf("configured row policy silently omitted: %s", compiled.SQLTemplate())
	}
	if CodeOf(err) != CodePermissionDenied {
		t.Fatalf("row policy must fail-closed PERMISSION_DENIED, got %v", err)
	}
}

func TestReviewUnboundGrantMustFailClosed(t *testing.T) {
	c, g := syntheticCatalog(), syntheticGrant()
	g.UserID, g.SourceID, g.GrantVersion, g.SourceVersion = "", "", 0, 0
	compiled, err := Compile(reviewQuery(t, reviewBase, c), c, g, DefaultQueryLimits())
	if err == nil {
		t.Fatalf("identity/source/version-free snapshot accepted: source=%q SQL=%s",
			compiled.SourceID(), compiled.SQLTemplate())
	}
}

type reviewReuseSource struct {
	n int
	b []byte
}

func (s *reviewReuseSource) Next() bool {
	s.n++
	if s.n > 2 {
		return false
	}
	s.b[0] = byte('a' + s.n - 1)
	return true
}
func (s *reviewReuseSource) Row() Row     { return Row{s.b} }
func (s *reviewReuseSource) Err() error   { return nil }
func (s *reviewReuseSource) Close() error { return nil }

func TestReviewScanMustDetachByteValues(t *testing.T) {
	now := time.Now()
	src := &reviewReuseSource{b: []byte("a")}
	cols := []CompiledColumn{{FieldID: "label", Type: TypeVarchar}}
	r, err := ScanRows(context.Background(), NewAttemptBudget(now, 5),
		func() time.Time { return now }, src, cols, 2, 1000)
	if err != nil {
		t.Fatal(err)
	}
	first, second := string(r.Rows[0][0].([]byte)), string(r.Rows[1][0].([]byte))
	if first != "a" || second != "b" {
		t.Fatalf("expected detached [a,b], got [%s,%s]", first, second)
	}
}

func TestReviewEncoderHardCapCannotBeRaisedByStructLiteral(t *testing.T) {
	e := &Encoder{MaxBytes: MaxRPCBytes * 4}
	cols := []CompiledColumn{{FieldID: "notes", Type: TypeText, Encoding: EncodingString}}
	row := strings.Repeat("x", 300000)
	raw, err := e.EncodeQueryResult(RequestID{Int: 1}, "synthetic-query", 1, cols,
		QueryResult{Rows: []Row{{row}}, ObservedRows: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > MaxRPCBytes {
		t.Fatalf("hard cap bypassed: got %d bytes, hard maximum %d", len(raw), MaxRPCBytes)
	}
}

func TestReviewFailureMustSetMCPIsError(t *testing.T) {
	raw, err := NewEncoder(MaxRPCBytes).EncodeFailure(RequestID{Int: 1}, "synthetic-query", CodePermissionDenied)
	if err != nil {
		t.Fatal(err)
	}
	var rpc struct {
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err = json.Unmarshal(raw, &rpc); err != nil {
		t.Fatal(err)
	}
	if !rpc.Result.IsError {
		t.Fatalf("failed call returned MCP success-shaped result: %s", raw)
	}
}

func TestReviewVisibleTablesMustNotReturnHiddenFields(t *testing.T) {
	c, g := syntheticCatalog(), syntheticGrant()
	c.SourceID = g.SourceID
	tg := g.Tables["sample_table"]
	tg.Fields = map[string]FieldGrant{"id": {Discover: true}}
	g.Tables = map[string]TableGrant{"sample_table": tg}
	visible := VisibleTables(c, g)
	if len(visible) != 1 {
		t.Fatalf("unexpected visible count %d", len(visible))
	}
	for _, f := range visible[0].Fields {
		if f.FieldID != "id" {
			t.Fatalf("discover-only result includes unauthorized field %q and physical identifier %q",
				f.FieldID, f.PhysicalName)
		}
	}
}

func TestReviewCompileMustRevalidateTypedValue(t *testing.T) {
	c, g := syntheticCatalog(), syntheticGrant()
	c.SourceID = g.SourceID
	q := reviewQuery(t, `{"schema_version":1,"table_id":"sample_table",`+
		`"select":[{"field":"id"}],"where":{"field":"quantity","op":"eq","value":1}}`, c)
	q.Where.Value.Integer = 1 << 40
	compiled, err := Compile(q, c, g, DefaultQueryLimits())
	if err == nil {
		t.Fatalf("out-of-range int32 AST compiled with args=%v", compiled.BindArgs())
	}
}

func TestReviewControls(t *testing.T) {
	c, g := syntheticCatalog(), syntheticGrant()
	c.SourceID = g.SourceID
	if _, err := Compile(reviewQuery(t, reviewBase, c), c, g, DefaultQueryLimits()); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		`{"schema_version":1,"schema_version":1,"table_id":"sample_table","select":[]}`,
		`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],"sql":"SELECT 1"}`,
		`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}],` +
			`"where":{"field":"id","op":"eq","value":9007199254740993}}`,
	} {
		if _, err := DecodeQuery([]byte(raw), c, DefaultQueryLimits()); err == nil {
			t.Fatalf("unexpected decode success for negative control %s", raw)
		}
	}
	q := reviewQuery(t, `{"schema_version":1,"table_id":"sample_table","select":[],`+
		`"aggregates":[{"id":"a1","op":"min","field":"hidden_value"}]}`, c)
	if _, err := Compile(q, c, g, DefaultQueryLimits()); err == nil {
		t.Fatal("hidden min bypass")
	}
}

func TestReviewMissingUserWithinBoundSource(t *testing.T) {
	c, g := syntheticCatalog(), syntheticGrant()
	c.SourceID = g.SourceID
	g.UserID = ""
	if _, err := Compile(reviewQuery(t, reviewBase, c), c, g, DefaultQueryLimits()); err == nil {
		t.Fatal("blank user accepted even with bound source and positive versions")
	}
}

type reviewLargeSource struct{ n int }

func (s *reviewLargeSource) Next() bool { s.n++; return s.n <= 10 }
func (s *reviewLargeSource) Row() Row {
	return Row{strings.Repeat(string(rune('a'+s.n)), 128*1024)}
}
func (s *reviewLargeSource) Err() error   { return nil }
func (s *reviewLargeSource) Close() error { return nil }

func TestReviewScanMustBoundBufferedBytes(t *testing.T) {
	now := time.Now()
	cols := []CompiledColumn{{FieldID: "notes", Type: TypeText}}
	r, err := ScanRows(context.Background(), NewAttemptBudget(now, 5),
		func() time.Time { return now }, &reviewLargeSource{}, cols, 10, 1000)
	if err != nil {
		return
	}
	total := 0
	for _, row := range r.Rows {
		total += len(row[0].(string))
	}
	if total > MaxRPCBytes {
		t.Fatalf("scan buffered %d raw text bytes without byte guard; final RPC limit=%d",
			total, MaxRPCBytes)
	}
}

func TestReviewAttemptBudgetHardCapCannotBeRaisedByLiteral(t *testing.T) {
	now := time.Now()
	b := AttemptBudget{StartedAt: now, Total: time.Hour}
	if err := b.CheckContext(context.Background(), now.Add(6*time.Second)); err == nil {
		t.Fatal("literal budget remains usable after hard 5-second attempt limit")
	}
}
