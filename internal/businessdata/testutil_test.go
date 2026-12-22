package businessdata

import (
	"encoding/json"
	"fmt"
	"testing"
)

// syntheticTable builds the in-memory catalog used by unit tests. All names
// and data are synthetic; no database or real business row is used.
func syntheticCatalog() Catalog {
	return Catalog{
		Version: 1,
		Tables: []Table{
			{
				TableID:            "sample_table",
				PhysicalName:       "sample_table",
				Enabled:            true,
				QueryEnabled:       true,
				EstimatedRows:      1000,
				StableSortKey:      []string{"id"},
				GroupIndexVerified: true,
				Indexes:            []Index{{Name: "PRIMARY", Unique: true, Columns: []string{"id"}}},
				Fields: []Field{
					{TableID: "sample_table", FieldID: "id", PhysicalName: "id", Type: TypeBigInt, Enabled: true, Nullable: false},
					{TableID: "sample_table", FieldID: "counter", PhysicalName: "counter", Type: TypeBigIntUnsigned, Enabled: true, Nullable: false},
					{TableID: "sample_table", FieldID: "amount", PhysicalName: "amount", Type: TypeDecimal, Decimal: &DecimalPrecision{Precision: 8, Scale: 2}, Enabled: true, Nullable: false},
					{TableID: "sample_table", FieldID: "quantity", PhysicalName: "quantity", Type: TypeInt, Enabled: true, Nullable: false},
					{TableID: "sample_table", FieldID: "label", PhysicalName: "label", Type: TypeVarchar, MaxChars: 200, Enabled: true, Nullable: false},
					{TableID: "sample_table", FieldID: "hidden_value", PhysicalName: "hidden_value", Type: TypeVarchar, MaxChars: 100, Enabled: true, Nullable: false},
					{TableID: "sample_table", FieldID: "notes", PhysicalName: "notes", Type: TypeText, Enabled: true, Nullable: true},
					{TableID: "sample_table", FieldID: "ratio", PhysicalName: "ratio", Type: TypeDouble, Enabled: true, Nullable: false},
					{TableID: "sample_table", FieldID: "created_at", PhysicalName: "created_at", Type: TypeDateTime, Enabled: true, Nullable: true},
				},
			},
			{
				TableID:       "child_table",
				PhysicalName:  "child_table",
				Enabled:       true,
				QueryEnabled:  true,
				EstimatedRows: 500,
				StableSortKey: []string{"pair_a", "pair_b"},
				Indexes:       []Index{{Name: "uniq_pair", Unique: true, Columns: []string{"pair_a", "pair_b"}}},
				Fields: []Field{
					{TableID: "child_table", FieldID: "pair_a", PhysicalName: "pair_a", Type: TypeBigInt, Enabled: true, Nullable: false},
					{TableID: "child_table", FieldID: "pair_b", PhysicalName: "pair_b", Type: TypeBigInt, Enabled: true, Nullable: false},
					{TableID: "child_table", FieldID: "parent_id", PhysicalName: "parent_id", Type: TypeBigInt, Enabled: true, Nullable: false},
					{TableID: "child_table", FieldID: "note", PhysicalName: "note", Type: TypeVarchar, MaxChars: 64, Enabled: true, Nullable: true},
				},
			},
			{
				TableID:       "disabled_table",
				PhysicalName:  "disabled_table",
				Enabled:       false,
				QueryEnabled:  false,
				EstimatedRows: 10,
				StableSortKey: []string{"id"},
				Fields: []Field{
					{TableID: "disabled_table", FieldID: "id", PhysicalName: "id", Type: TypeBigInt, Enabled: true, Nullable: false},
				},
			},
			{
				TableID:       "nullable_key_table",
				PhysicalName:  "nullable_key_table",
				Enabled:       true,
				QueryEnabled:  true,
				EstimatedRows: 100,
				StableSortKey: []string{"id"},
				Fields: []Field{
					{TableID: "nullable_key_table", FieldID: "id", PhysicalName: "id", Type: TypeBigInt, Enabled: true, Nullable: true},
				},
			},
			{
				TableID:       "large_table",
				PhysicalName:  "large_table",
				Enabled:       true,
				QueryEnabled:  true,
				EstimatedRows: 60000,
				StableSortKey: []string{"id"},
				Indexes: []Index{
					{Name: "PRIMARY", Unique: true, Columns: []string{"id"}},
					{Name: "idx_label", Columns: []string{"label"}},
				},
				Fields: []Field{
					{TableID: "large_table", FieldID: "id", PhysicalName: "id", Type: TypeBigInt, Enabled: true, Nullable: false},
					{TableID: "large_table", FieldID: "label", PhysicalName: "label", Type: TypeVarchar, MaxChars: 200, Enabled: true, Nullable: false},
				},
			},
			{
				TableID:       "unknown_size_table",
				PhysicalName:  "unknown_size_table",
				Enabled:       true,
				QueryEnabled:  true,
				EstimatedRows: 0,
				StableSortKey: []string{"id"},
				Indexes:       []Index{{Name: "PRIMARY", Unique: true, Columns: []string{"id"}}, {Name: "idx_label", Columns: []string{"label"}}},
				Fields: []Field{
					{TableID: "unknown_size_table", FieldID: "id", PhysicalName: "id", Type: TypeBigInt, Enabled: true, Nullable: false},
					{TableID: "unknown_size_table", FieldID: "label", PhysicalName: "label", Type: TypeVarchar, MaxChars: 200, Enabled: true, Nullable: false},
				},
			},
			{
				TableID:       "mid_table",
				PhysicalName:  "mid_table",
				Enabled:       true,
				QueryEnabled:  true,
				EstimatedRows: 15000,
				StableSortKey: []string{"id"},
				Indexes:       []Index{{Name: "PRIMARY", Unique: true, Columns: []string{"id"}}},
				Fields: []Field{
					{TableID: "mid_table", FieldID: "id", PhysicalName: "id", Type: TypeBigInt, Enabled: true, Nullable: false},
					{TableID: "mid_table", FieldID: "label", PhysicalName: "label", Type: TypeVarchar, MaxChars: 200, Enabled: true, Nullable: false},
				},
			},
		},
		Relations: []Relation{
			{
				RelationID: "verified_child", FromTableID: "sample_table", TargetTableID: "child_table",
				Verified: true, Enabled: true,
				Keys: []KeyPair{{FromFieldID: "id", ToFieldID: "parent_id"}},
			},
			{
				RelationID: "unverified_child", FromTableID: "sample_table", TargetTableID: "child_table",
				Verified: false, Enabled: false,
				Keys: []KeyPair{{FromFieldID: "id", ToFieldID: "parent_id"}},
			},
		},
	}
}

func syntheticGrant() VerifiedGrant {
	g := VerifiedGrant{
		UserID:         "user-synthetic-1",
		SourceID:       "source-synthetic-1",
		SourceEnabled:  true,
		CatalogVersion: 1,
		GrantVersion:   7,
		SourceVersion:  3,
		Tables: map[string]TableGrant{
			"sample_table": {
				Actions: TableActions{Discover: true, Schema: true, Query: true, CountRows: true},
				Fields: map[string]FieldGrant{
					"id":           allFieldGrant("count", "min", "max"),
					"counter":      allFieldGrant("count", "min", "max"),
					"amount":       allFieldGrant("count", "min", "max"),
					"quantity":     allFieldGrant("count", "min", "max"),
					"label":        allFieldGrant("count", "min", "max"),
					"hidden_value": {AggregateOp: map[string]bool{"min": true}}, // no project/filter/discover/schema; only min op
					"notes":        allFieldGrant(),                             // select/is_null only for text
					"ratio":        allFieldGrant(),
					"created_at":   allFieldGrant(),
				},
			},
			"child_table": {
				Actions: TableActions{Discover: true, Schema: true, Query: true},
				Fields: map[string]FieldGrant{
					"pair_a":    allFieldGrant("count"),
					"pair_b":    allFieldGrant("count"),
					"parent_id": allFieldGrant("count"),
					"note":      allFieldGrant(),
				},
			},
			"nullable_key_table": {
				Actions: TableActions{Discover: true, Schema: true, Query: true},
				Fields: map[string]FieldGrant{
					"id": allFieldGrant(),
				},
			},
			"large_table": {
				Actions: TableActions{Discover: true, Schema: true, Query: true, CountRows: true},
				Fields: map[string]FieldGrant{
					"id":    allFieldGrant("count", "min", "max"),
					"label": allFieldGrant("count", "min", "max"),
				},
			},
			"unknown_size_table": {
				Actions: TableActions{Discover: true, Schema: true, Query: true, CountRows: true},
				Fields: map[string]FieldGrant{
					"id":    allFieldGrant("count", "min", "max"),
					"label": allFieldGrant("count", "min", "max"),
				},
			},
			"mid_table": {
				Actions: TableActions{Discover: true, Schema: true, Query: true, CountRows: true},
				Fields: map[string]FieldGrant{
					"id":    allFieldGrant("count", "min", "max"),
					"label": allFieldGrant("count", "min", "max"),
				},
			},
		},
	}
	return g
}

func allFieldGrant(aggOps ...string) FieldGrant {
	ops := make(map[string]bool, len(aggOps))
	for _, op := range aggOps {
		ops[op] = true
	}
	return FieldGrant{
		Discover: true, Schema: true, Project: true, Filter: true,
		Order: true, Group: true, Join: true, AggregateOp: ops,
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	return b
}

func mustDecodeQuery(t *testing.T, raw []byte) *Query {
	t.Helper()
	q, err := DecodeQuery(raw, syntheticCatalog(), DefaultQueryLimits())
	if err != nil {
		t.Fatalf("DecodeQuery: %v", err)
	}
	return q
}

func mustCompile(t *testing.T, raw []byte) *CompiledQuery {
	t.Helper()
	c := syntheticCatalog()
	g := syntheticGrant()
	q := mustDecodeQuery(t, raw)
	if err := AuthorizeQuery(q, c, g); err != nil {
		t.Fatalf("AuthorizeQuery: %v", err)
	}
	cq, err := Compile(q, c, g, DefaultQueryLimits())
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	return cq
}

func wantCode(t *testing.T, err error, want Code, context string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected error %s, got nil", context, want)
	}
	if got := CodeOf(err); got != want {
		t.Fatalf("%s: expected code %s, got %s (%v)", context, want, got, err)
	}
}

func sampleQuery(extra map[string]any) map[string]any {
	base := map[string]any{
		"schema_version": 1,
		"table_id":       "sample_table",
		"select":         []any{map[string]any{"field": "id"}},
	}
	for k, v := range extra {
		base[k] = v
	}
	return base
}

var _ = fmt.Sprintf
