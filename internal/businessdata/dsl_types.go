package businessdata

import (
	"fmt"
	"strings"
)

// Tool names accepted by the business-data surface.
const (
	ToolListTables = "list_data_tables"
	ToolGetSchema  = "get_data_table_schema"
	ToolQuery      = "query_business_data"
)

// Use identifies one authorization purpose for a field reference.
type Use string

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

// normalizeQueryLimits fills zero/negative limit fields with contract
// defaults so partial caller-supplied limit structs cannot accidentally set
// unvalidated zero ceilings.
func normalizeQueryLimits(l QueryLimits) QueryLimits {
	d := DefaultQueryLimits()
	if l.MaxRequestBytes <= 0 {
		l.MaxRequestBytes = d.MaxRequestBytes
	}
	if l.MaxDepth <= 0 {
		l.MaxDepth = d.MaxDepth
	}
	if l.MaxLeaves <= 0 {
		l.MaxLeaves = d.MaxLeaves
	}
	if l.MaxValueBytes <= 0 {
		l.MaxValueBytes = d.MaxValueBytes
	}
	if l.MaxSelect <= 0 {
		l.MaxSelect = d.MaxSelect
	}
	if l.MaxJoins <= 0 {
		l.MaxJoins = d.MaxJoins
	}
	if l.MaxGroupBy <= 0 {
		l.MaxGroupBy = d.MaxGroupBy
	}
	if l.MaxAggregates <= 0 {
		l.MaxAggregates = d.MaxAggregates
	}
	if l.MaxOrderBy <= 0 {
		l.MaxOrderBy = d.MaxOrderBy
	}
	if l.MaxInValues <= 0 {
		l.MaxInValues = d.MaxInValues
	}
	if l.MaxLimit <= 0 {
		l.MaxLimit = d.MaxLimit
	}
	if l.MaxOffset <= 0 {
		l.MaxOffset = d.MaxOffset
	}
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
