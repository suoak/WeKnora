package businessdata

import (
	"fmt"
	"strings"
)

// Tool names accepted by the business-data surface.
// Tool names accepted by the business-data surface.
const (
	ToolListTables = "list_data_tables"
	ToolGetSchema  = "get_data_table_schema"
	ToolQuery      = "query_business_data"
)

// Use identifies one authorization purpose for a field reference.
type Use string

// Use purpose identifiers for field authorization.
const (
	UseDiscover  Use = "discover"
	UseSchema    Use = "schema"
	UseProject   Use = "project"
	UseFilter    Use = "filter"
	UseOrder     Use = "order"
	UseGroup     Use = "group"
	UseJoin      Use = "join"
	UseQuery     Use = "query"
	UseAggregate Use = "aggregate"
)

// Aggregate operation names from the 07 schema.
// Aggregate operation identifiers.
const (
	AggCountRows     = "count_rows"
	AggCount         = "count"
	AggCountDistinct = "count_distinct"
	AggSum           = "sum"
	AggAvg           = "avg"
	AggMin           = "min"
	AggMax           = "max"
)

// Predicate operators.
// OpEq compares a field for equality.
const (
	OpEq        = "eq"
	OpNe        = "ne"
	OpLt        = "lt"
	OpLte       = "lte"
	OpGt        = "gt"
	OpGte       = "gte"
	OpIn        = "in"
	OpIsNull    = "is_null"
	OpIsNotNull = "is_not_null"
	OpPrefix    = "prefix"
)

// FieldRef is a client field reference: either a base-table field_id or a
// relation_id.field_id referring to the target table of a selected relation.
// SQL aliases are never accepted from clients.
type FieldRef struct {
	Raw        string // canonical client form as supplied
	RelationID string // empty for base table
	FieldID    string
}

// Qualified reports whether the reference targets a joined relation.
func (r FieldRef) Qualified() bool { return r.RelationID != "" }

// ParseFieldRef parses the controlled field reference syntax:
// field_id | relation_id.field_id. Both parts must match the controlled
// identifier pattern; an empty relation or field, extra dots, uppercase,
// whitespace, backticks or SQL characters are rejected.
func ParseFieldRef(raw string) (FieldRef, error) {
	if raw == "" || len(raw) > 129 || !utf8ValidString(raw) {
		return FieldRef{}, fmt.Errorf("invalid field reference")
	}
	dot := strings.IndexByte(raw, '.')
	if dot < 0 {
		if !IsValidIdentifier(raw) {
			return FieldRef{}, fmt.Errorf("invalid field reference")
		}
		return FieldRef{Raw: raw, FieldID: raw}, nil
	}
	relation := raw[:dot]
	field := raw[dot+1:]
	if !IsValidIdentifier(relation) || !IsValidIdentifier(field) {
		return FieldRef{}, fmt.Errorf("invalid qualified field reference")
	}
	return FieldRef{Raw: raw, RelationID: relation, FieldID: field}, nil
}

// Canonical returns the canonical string form of a field reference.
func (r FieldRef) Canonical() string {
	if r.RelationID == "" {
		return r.FieldID
	}
	return r.RelationID + "." + r.FieldID
}

// Predicate is a typed filter node. Exactly one of the variants is active,
// selected by Kind.
type Predicate struct {
	Kind     PredicateKind
	Children []Predicate // for And/Or
	Field    FieldRef    // for comparison / null / prefix
	Op       string
	Value    TypedValue // scalar comparison / prefix
	InValues []TypedValue
}

// PredicateKind distinguishes structural and leaf predicates.
type PredicateKind uint8

// Predicate structural and leaf kinds.
const (
	PredicateAnd PredicateKind = iota + 1
	PredicateOr
	PredicateComparison
	PredicateNullCheck
	PredicatePrefix
	PredicateIn
)

// TypedValue is a catalog-typed filter value. It never holds a float64 for
// bigint/unsigned bigint/DECIMAL: those are kept as canonical decimal
// strings and validated by exact integer/scale arithmetic.
type TypedValue struct {
	Type    FieldType
	Kind    valueKind
	Str     string // canonical string for bigint/uint64/decimal, varchar/text/datetime
	Integer int64  // for int/tinyint
	Float   float64
	Bool    bool
	// DigitCount and FractionDigits describe exact non-negative integer
	// magnitudes measured from canonical decimal strings, used for bigint /
	// decimal range validation without float64 or strconv on huge literals.
	DigitCount     int
	FractionDigits int
}

type valueKind uint8

const (
	valueString valueKind = iota + 1
	valueInteger
	valueFloat
	valueBool
)

// JoinSpec is a client join request: relation_id plus inner/left kind.
type JoinSpec struct {
	RelationID string
	Kind       string
}

// Aggregate is one entry of the aggregates array.
type Aggregate struct {
	ID    string
	Op    string
	Field FieldRef // empty for count_rows
}

// OrderItem is one order_by entry: either a field or an aggregate_id.
type OrderItem struct {
	Field       FieldRef
	AggregateID string
	Direction   string
}

// Having is the optional aggregate filter.
type Having struct {
	AggregateID string
	Op          string
	Value       TypedValue
}

// Query is the typed, validated query_business_data request.
type Query struct {
	SchemaVersion int64
	TableID       string
	Select        []FieldRef
	Where         *Predicate
	Joins         []JoinSpec
	GroupBy       []FieldRef
	Aggregates    []Aggregate
	Having        *Having
	OrderBy       []OrderItem
	Limit         int
	Offset        int

	// References records every field reference and its authorization uses in
	// a deterministic order. Clients cannot supply or skip it.
	References []Reference
}

// Reference is one field (or table action) reference together with the
// authorization purpose it requires.
type Reference struct {
	Use        Use
	RelationID string // relation scope, empty for base table
	TableID    string
	FieldID    string
	Aggregate  string // aggregate op when checked against aggregate_ops
	Position   string // human-stable position label, e.g. "where", "auto_order"
}

// CanonicalKey identifies a reference for de-duplication and version checks.
func (r Reference) CanonicalKey() string {
	return string(r.Use) + "|" + r.RelationID + "|" + r.TableID + "|" + r.FieldID + "|" + r.Aggregate
}

// QueryLimits bounds the DSL structure and request size.
type QueryLimits struct {
	MaxRequestBytes int
	MaxDepth        int
	MaxLeaves       int
	MaxValueBytes   int
	MaxSelect       int
	MaxJoins        int
	MaxGroupBy      int
	MaxAggregates   int
	MaxOrderBy      int
	MaxInValues     int
	MaxLimit        int
	MaxOffset       int
}

// normalizeQueryLimits clamps caller-supplied limits to the hard contract
// ceilings. Non-positive or missing values fall back to the default; values
// above the contract ceiling are clamped down. Callers may only tighten
// limits, never expand them by constructing a QueryLimits literal.
func normalizeQueryLimits(l QueryLimits) QueryLimits {
	d := DefaultQueryLimits()
	clamp := func(v, ceiling int) int {
		if v <= 0 || v > ceiling {
			return ceiling
		}
		return v
	}
	l.MaxRequestBytes = clamp(l.MaxRequestBytes, d.MaxRequestBytes)
	l.MaxDepth = clamp(l.MaxDepth, d.MaxDepth)
	l.MaxLeaves = clamp(l.MaxLeaves, d.MaxLeaves)
	l.MaxValueBytes = clamp(l.MaxValueBytes, d.MaxValueBytes)
	l.MaxSelect = clamp(l.MaxSelect, d.MaxSelect)
	l.MaxJoins = clamp(l.MaxJoins, d.MaxJoins)
	l.MaxGroupBy = clamp(l.MaxGroupBy, d.MaxGroupBy)
	l.MaxAggregates = clamp(l.MaxAggregates, d.MaxAggregates)
	l.MaxOrderBy = clamp(l.MaxOrderBy, d.MaxOrderBy)
	l.MaxInValues = clamp(l.MaxInValues, d.MaxInValues)
	l.MaxLimit = clamp(l.MaxLimit, d.MaxLimit)
	l.MaxOffset = clamp(l.MaxOffset, d.MaxOffset)
	return l
}

// DefaultQueryLimits returns the contract structural limits.
func DefaultQueryLimits() QueryLimits {
	return QueryLimits{
		MaxRequestBytes: DefaultRequestMaxBytes,
		MaxDepth:        DefaultDSLPredicateDepth,
		MaxLeaves:       DefaultDSLMaxLeaves,
		MaxValueBytes:   DefaultDSLValueMaxBytes,
		MaxSelect:       40,
		MaxJoins:        2,
		MaxGroupBy:      8,
		MaxAggregates:   8,
		MaxOrderBy:      8,
		MaxInValues:     100,
		MaxLimit:        1000,
		MaxOffset:       10000,
	}
}

func utf8ValidString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return validUTF8String(s)
		}
	}
	return true
}
