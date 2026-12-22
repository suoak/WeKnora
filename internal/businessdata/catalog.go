package businessdata

import (
	"fmt"
	"strings"
)

// FieldType is the closed set of MySQL column types understood by the
// business-data DSL. The catalog maps declarations to these types; clients
// never supply them.
type FieldType string

// Catalog field type identifiers.
const (
	TypeBigInt         FieldType = "bigint"
	TypeBigIntUnsigned FieldType = "bigint_unsigned"
	TypeInt            FieldType = "int"
	TypeTinyInt        FieldType = "tinyint"
	TypeFloat          FieldType = "float"
	TypeDouble         FieldType = "double"
	TypeDecimal        FieldType = "decimal"
	TypeVarchar        FieldType = "varchar"
	TypeText           FieldType = "text"
	TypeLongText       FieldType = "longtext"
	TypeDateTime       FieldType = "datetime"
)

// Encoding is the JSON representation rule for a catalog field value.
type Encoding string

// Catalog output encoding identifiers.
const (
	EncodingString   Encoding = "string"
	EncodingNumber   Encoding = "number"
	EncodingApprox   Encoding = "number_approx"
	EncodingDateTime Encoding = "datetime"
)

// EncodingFor returns the output encoding for a field type. bigint, unsigned
// bigint and DECIMAL are emitted as JSON strings so no value passes through
// float64; float/double are finite JSON numbers marked approximate; datetime
// keeps the original no-timezone precision string.
func EncodingFor(t FieldType) Encoding {
	switch t {
	case TypeBigInt, TypeBigIntUnsigned, TypeDecimal:
		return EncodingString
	case TypeInt, TypeTinyInt:
		return EncodingNumber
	case TypeFloat, TypeDouble:
		return EncodingApprox
	case TypeDateTime:
		return EncodingDateTime
	default:
		return EncodingString
	}
}

// IsTextType reports whether the type is a large text type with the P0
// conservative operation restrictions.
func (t FieldType) IsTextType() bool {
	return t == TypeText || t == TypeLongText
}

// IsNumeric reports whether the type accepts numeric comparison values.
func (t FieldType) IsNumeric() bool {
	switch t {
	case TypeBigInt, TypeBigIntUnsigned, TypeInt, TypeTinyInt, TypeFloat, TypeDouble, TypeDecimal:
		return true
	default:
		return false
	}
}

// DecimalPrecision is the (precision, scale) of a DECIMAL column.
type DecimalPrecision struct {
	Precision int
	Scale     int
}

// Field is a catalog field. FieldID is the logical identifier clients see;
// PhysicalName is trusted catalog metadata and is never accepted from a
// client request or exposed in catalog outputs.
type Field struct {
	TableID      string
	FieldID      string
	PhysicalName string
	Type         FieldType
	Decimal      *DecimalPrecision // required when Type == TypeDecimal
	MaxChars     int               // varchar char bound, e.g. 60; 0 when unbounded
	Nullable     bool
	Enabled      bool
}

// EffectivePhysical returns the physical column name, defaulting to FieldID
// when the catalog did not specify a separate mapping.
func (f Field) EffectivePhysical() string {
	if f.PhysicalName != "" {
		return f.PhysicalName
	}
	return f.FieldID
}

// Index describes one verified catalog index (by logical column IDs). It is
// server metadata used only by the conservative static budget checks.
type Index struct {
	Name    string
	Unique  bool
	Columns []string
	// JoinKeys marks indexes usable directly for join equality prefixes.
	// Kept as server metadata only.
}

// Table is a catalog table. StableSortKey lists the columns that form a
// verified NOT NULL unique key usable for deterministic ordering/paging.
// EstimatedRows is the trusted metadata row estimate reported by a prior
// read-only catalog probe (0 means unknown; a non-positive estimate is
// treated as unknown and rejected by large-table/aggregate budgets).
type Table struct {
	TableID       string
	PhysicalName  string
	Enabled       bool
	QueryEnabled  bool
	EstimatedRows int64
	StableSortKey []string
	// PrimaryKey is the trusted leading index key for keyset paging. When
	// non-empty it must equal StableSortKey in order; a mismatch is treated
	// as an unverified key and keyset paging is rejected.
	PrimaryKey []string
	Indexes    []Index
	Fields     []Field
	// GroupIndexVerified records that a reviewed catalog/index check has
	// confirmed GROUP BY support for this table's grouped columns. It
	// defaults false: P0 GROUP BY is rejected until verified, because no
	// unverified index-prefix behavior may be assumed.
	GroupIndexVerified bool
}

// EffectivePhysical returns the physical table name, defaulting to TableID.
func (t Table) EffectivePhysical() string {
	if t.PhysicalName != "" {
		return t.PhysicalName
	}
	return t.TableID
}

// Field looks up a field by logical ID within the table.
func (t Table) Field(fieldID string) (Field, bool) {
	for _, f := range t.Fields {
		if f.FieldID == fieldID {
			return f, true
		}
	}
	return Field{}, false
}

// KeyPair is a fixed join equality between a column in the relation's source
// table and a column in the target table. Both are server catalog metadata.
type KeyPair struct {
	FromFieldID string
	ToFieldID   string
}

// Relation is a server-registered join edge. In P0 every candidate relation
// is unverified/disabled; the compiler refuses non-empty joins unless a
// synthetic test catalog explicitly registers an approved relation.
type Relation struct {
	RelationID    string
	FromTableID   string
	TargetTableID string
	Verified      bool
	Enabled       bool
	Keys          []KeyPair
}

// Catalog is the trusted server-side set of tables, fields and relations. It
// is immutable after construction. Catalog outputs never expose physical
// identifiers, table enums or unauthorized entries.
type Catalog struct {
	// SourceID binds the catalog to one configured business-data source.
	// When both the catalog and grant carry a source ID they must match, so
	// a snapshot from one tenant/source never authorizes a query against
	// another. Empty means the source domain is supplied by the caller's
	// trusted snapshot aggregation; grant and compile still require one.
	SourceID  string
	Version   int64
	Tables    []Table
	Relations []Relation
}

// Validate checks catalog integrity: positive version, well-formed IDs,
// unique identifiers, consistent decimal metadata and valid relation edges.
func (c Catalog) Validate() error {
	if c.SourceID == "" || len(c.SourceID) > 128 {
		return fmt.Errorf("catalog: source_id is required and bounded")
	}
	if c.Version < 1 {
		return fmt.Errorf("catalog: schema_version must be positive")
	}
	seenTables := make(map[string]struct{}, len(c.Tables))
	for _, t := range c.Tables {
		if !IsValidIdentifier(t.TableID) {
			return fmt.Errorf("catalog: invalid table_id")
		}
		if _, dup := seenTables[t.TableID]; dup {
			return fmt.Errorf("catalog: duplicate table_id")
		}
		seenTables[t.TableID] = struct{}{}
		seenFields := make(map[string]struct{}, len(t.Fields))
		for _, f := range t.Fields {
			if !IsValidIdentifier(f.FieldID) {
				return fmt.Errorf("catalog: invalid field_id")
			}
			if f.PhysicalName != "" && !isSafePhysicalIdentifier(f.PhysicalName) {
				return fmt.Errorf("catalog: invalid physical field name")
			}
			if _, dup := seenFields[f.FieldID]; dup {
				return fmt.Errorf("catalog: duplicate field_id")
			}
			seenFields[f.FieldID] = struct{}{}
			switch f.Type {
			case TypeBigInt, TypeBigIntUnsigned, TypeInt, TypeTinyInt, TypeFloat,
				TypeDouble, TypeVarchar, TypeText, TypeLongText, TypeDateTime:
			case TypeDecimal:
				if f.Decimal == nil || f.Decimal.Precision < 1 || f.Decimal.Precision > 65 ||
					f.Decimal.Scale < 0 || f.Decimal.Scale > f.Decimal.Precision {
					return fmt.Errorf("catalog: invalid decimal specification")
				}
			default:
				return fmt.Errorf("catalog: unsupported field type")
			}
			if f.MaxChars < 0 {
				return fmt.Errorf("catalog: invalid max chars")
			}
		}
		// Stable sort key columns must exist in the table and, when a primary
		// key is declared, match its exact order so keyset paging stays valid.
		for _, key := range t.StableSortKey {
			if _, ok := t.Field(key); !ok {
				return fmt.Errorf("catalog: stable_sort_key references unknown field")
			}
		}
		if len(t.PrimaryKey) > 0 {
			if len(t.PrimaryKey) != len(t.StableSortKey) {
				return fmt.Errorf("catalog: primary_key must match stable_sort_key")
			}
			for i := range t.PrimaryKey {
				if t.PrimaryKey[i] != t.StableSortKey[i] {
					return fmt.Errorf("catalog: primary_key order must match stable_sort_key")
				}
			}
		}
	}
	seenRelations := make(map[string]struct{}, len(c.Relations))
	for _, r := range c.Relations {
		if !IsValidIdentifier(r.RelationID) {
			return fmt.Errorf("catalog: invalid relation_id")
		}
		if _, dup := seenRelations[r.RelationID]; dup {
			return fmt.Errorf("catalog: duplicate relation_id")
		}
		seenRelations[r.RelationID] = struct{}{}
		from, ok := c.Table(r.FromTableID)
		if !ok {
			return fmt.Errorf("catalog: relation source table missing")
		}
		target, ok := c.Table(r.TargetTableID)
		if !ok {
			return fmt.Errorf("catalog: relation target table missing")
		}
		if len(r.Keys) == 0 {
			return fmt.Errorf("catalog: relation requires key pairs")
		}
		for _, k := range r.Keys {
			if _, ok := from.Field(k.FromFieldID); !ok {
				return fmt.Errorf("catalog: relation from field missing")
			}
			if _, ok := target.Field(k.ToFieldID); !ok {
				return fmt.Errorf("catalog: relation to field missing")
			}
		}
	}
	return nil
}

// Table looks up a table by logical ID.
func (c Catalog) Table(tableID string) (Table, bool) {
	for _, t := range c.Tables {
		if t.TableID == tableID {
			return t, true
		}
	}
	return Table{}, false
}

// Usable reports whether the table exists and is enabled/queryable.
func (t Table) Usable() bool {
	return t.Enabled && t.QueryEnabled
}

// ResolvedStableSortKey returns the table's verified stable sort key columns
// when every component is present, non-nullable, enabled and of a type
// usable for ordering. Otherwise it reports not usable.
func (t Table) ResolvedStableSortKey() ([]Field, bool) {
	if len(t.StableSortKey) == 0 {
		return nil, false
	}
	out := make([]Field, 0, len(t.StableSortKey))
	seen := make(map[string]struct{}, len(t.StableSortKey))
	for _, key := range t.StableSortKey {
		if _, dup := seen[key]; dup {
			return nil, false
		}
		seen[key] = struct{}{}
		f, ok := t.Field(key)
		if !ok || !f.Enabled || f.Nullable || f.Type.IsTextType() {
			return nil, false
		}
		out = append(out, f)
	}
	return out, true
}

// KeysetKey returns the verified leading key columns usable for keyset
// paging. The primary key must be declared, non-empty, and exactly equal in
// order to the verified stable sort key; otherwise keyset paging is refused.
func (t Table) KeysetKey() ([]Field, bool) {
	if len(t.PrimaryKey) == 0 || len(t.PrimaryKey) != len(t.StableSortKey) {
		return nil, false
	}
	for i := range t.PrimaryKey {
		if t.PrimaryKey[i] != t.StableSortKey[i] {
			return nil, false
		}
	}
	return t.ResolvedStableSortKey()
}

// HasIndexPrefix reports whether some catalog index supports the supplied
// filter columns as a leftmost prefix. columns is in filter-equality order:
// for a single index to serve the whole filter, every supplied column must
// appear at the same leading position of that index. Callers that combine
// multiple independent equality/range terms must check each one separately
// and never treat a set of columns as supported merely because an index
// mentions them somewhere.
func (t Table) HasIndexPrefix(columns []string) bool {
	if len(columns) == 0 {
		return false
	}
	for _, idx := range t.Indexes {
		if len(idx.Columns) < len(columns) {
			continue
		}
		ok := true
		for i, col := range columns {
			if idx.Columns[i] != col {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// HasIndexFor reports whether the supplied filter columns, in order, form a
// leftmost prefix of one catalog index. A set of columns is never treated as
// indexed merely because an index contains them somewhere; callers checking
// several independent filter terms must check each term separately.
func (t Table) HasIndexFor(fields []string) bool {
	if len(fields) == 0 {
		return false
	}
	ordered := make([]string, 0, len(fields))
	seen := make(map[string]struct{}, len(fields))
	for _, f := range fields {
		if _, dup := seen[f]; dup {
			continue
		}
		seen[f] = struct{}{}
		ordered = append(ordered, f)
	}
	return t.HasIndexPrefix(ordered)
}

// IsValidIdentifier accepts the controlled client identifier pattern
// ^[a-z][a-z0-9_]{0,63}$.
func IsValidIdentifier(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		isLower := ch >= 'a' && ch <= 'z'
		isDigit := ch >= '0' && ch <= '9'
		underscore := ch == '_'
		if i == 0 {
			if !isLower {
				return false
			}
			continue
		}
		if !isLower && !isDigit && !underscore {
			return false
		}
	}
	return true
}

// isSafePhysicalIdentifier accepts catalog physical identifiers that are
// safe to quote (letters, digits, underscore, dollar; first char not a digit).
// Quoting is still applied when emitting SQL; this is a second guard against
// catalog misconfiguration. Reserved words are rejected to avoid ambiguity.
func isSafePhysicalIdentifier(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		isAlpha := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
		isDigit := ch >= '0' && ch <= '9'
		if i == 0 {
			if !isAlpha && ch != '_' {
				return false
			}
			continue
		}
		if !isAlpha && !isDigit && ch != '_' && ch != '$' {
			return false
		}
	}
	lower := strings.ToLower(s)
	if _, reserved := sqlReservedWords[lower]; reserved {
		return false
	}
	return true
}

// sqlReservedWords is a conservative MySQL reserved word set. Catalog
// physical identifiers matching these are rejected instead of quoted.
var sqlReservedWords = map[string]bool{}

func init() {
	words := []string{
		"accessible", "add", "all", "alter", "analyze", "and", "as", "asc", "asensitive",
		"before", "between", "bigint", "binary", "blob", "both", "by", "call", "cascade",
		"case", "change", "char", "character", "check", "collate", "column", "condition",
		"constraint", "continue", "convert", "create", "cross", "cube", "cume_dist",
		"current_date", "current_time", "current_timestamp", "current_user", "cursor",
		"database", "databases", "day_hour", "day_microsecond", "day_minute", "day_second",
		"dec", "decimal", "declare", "default", "delayed", "delete", "dense_rank", "desc",
		"describe", "deterministic", "distinct", "distinctrow", "div", "double", "drop",
		"dual", "each", "else", "elseif", "empty", "enclosed", "escaped", "except",
		"exists", "exit", "explain", "false", "fetch", "first_value", "float", "float4",
		"float8", "for", "force", "foreign", "from", "fulltext", "function", "generated",
		"get", "grant", "group", "grouping", "groups", "having", "high_priority",
		"hour_microsecond", "hour_minute", "hour_second", "if", "ignore", "in", "index",
		"infile", "inner", "inout", "insensitive", "insert", "int", "int1", "int2",
		"int3", "int4", "int8", "integer", "intersect", "interval", "into", "io_after_gtids",
		"io_before_gtids", "is", "iterate", "join", "json_table", "key", "keys", "kill",
		"lag", "last_value", "lateral", "lead", "leading", "leave", "left", "like", "limit",
		"linear", "lines", "load", "localtime", "localtimestamp", "lock", "long", "longblob",
		"longtext", "loop", "low_priority", "master_bind", "master_ssl_verify_server_cert",
		"match", "maxvalue", "mediumblob", "mediumint", "mediumtext", "middleint",
		"minute_microsecond", "minute_second", "mod", "modifies", "natural", "not",
		"no_write_to_binlog", "nth_value", "ntile", "null", "numeric", "of", "on", "optimize",
		"optimizer_costs", "option", "optionally", "or", "order", "out", "outer", "outfile",
		"over", "partition", "percent_rank", "precision", "primary", "procedure", "purge",
		"range", "rank", "read", "reads", "read_write", "real", "recursive", "references",
		"regexp", "release", "rename", "repeat", "replace", "require", "resignal", "restrict",
		"return", "revoke", "right", "rlike", "row", "rows", "row_number", "schema",
		"schemas", "second_microsecond", "select", "sensitive", "separator", "set", "show",
		"signal", "smallint", "spatial", "specific", "sql", "sqlexception", "sqlstate",
		"sqlwarning", "sql_big_result", "sql_calc_found_rows", "sql_small_result", "ssl",
		"starting", "stored", "straight_join", "system", "table", "terminated", "then",
		"tinyblob", "tinyint", "tinytext", "to", "trailing", "trigger", "true", "undo",
		"union", "unique", "unlock", "unsigned", "update", "usage", "use", "using",
		"utc_date", "utc_time", "utc_timestamp", "values", "varbinary", "varchar",
		"varcharacter", "varying", "virtual", "when", "where", "while", "window", "with",
		"write", "xor", "year_month", "zerofill", "sleep", "benchmark",
	}
	for _, w := range words {
		sqlReservedWords[w] = true
	}
}

// QuoteIdent quotes a trusted catalog identifier with MySQL backticks. It
// must only ever be called with catalog metadata that passed
// isSafePhysicalIdentifier; it still escapes embedded backticks defensively.
func QuoteIdent(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}
