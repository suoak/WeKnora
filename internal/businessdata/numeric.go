package businessdata

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxInt53 = int64(1)<<53 - 1
	minInt53 = -maxInt53
)

func validUTF8String(s string) bool {
	return utf8.ValidString(s)
}

// parseTypedValue converts one client-supplied JSON value tree node into a
// TypedValue validated against the catalog field type. Rules from the D0
// contract:
//
//   - bigint, unsigned bigint and DECIMAL accept only canonical decimal JSON
//     strings. JSON numbers are rejected even when integral. No float64
//     intermediate is ever used for these types.
//   - other integer types accept only integral JSON numbers within the column
//     range and |value| <= 2^53-1.
//   - float/double accept finite JSON numbers and are marked approximate.
//   - varchar/text/longtext accept valid UTF-8 JSON strings whose actual byte
//     length is <= 4096; the schema maxLength is only a character bound.
//   - datetime accepts JSON strings (no automatic timezone interpretation).
//   - JSON null is rejected; NULL is expressed only with is_null/is_not_null.
func parseTypedValue(node *jsonNode, field Field, limits QueryLimits) (TypedValue, error) {
	if node == nil {
		return TypedValue{}, fmt.Errorf("missing value")
	}
	if node.kind == kindNull {
		return TypedValue{}, fmt.Errorf("null value is not allowed")
	}
	maxBytes := limits.MaxValueBytes
	if maxBytes <= 0 {
		maxBytes = DefaultDSLValueMaxBytes
	}
	switch field.Type {
	case TypeBigInt, TypeBigIntUnsigned, TypeDecimal:
		if node.kind != kindString {
			return TypedValue{}, fmt.Errorf("bigint/decimal value must be a canonical decimal string")
		}
		if !utf8.ValidString(node.str) || len(node.str) > maxBytes {
			return TypedValue{}, fmt.Errorf("value too large")
		}
		if err := validateDecimalString(node.str, field); err != nil {
			return TypedValue{}, err
		}
		return TypedValue{Type: field.Type, Kind: valueString, Str: node.str}, nil
	case TypeInt, TypeTinyInt:
		if node.kind != kindNumber {
			return TypedValue{}, fmt.Errorf("integer value must be a JSON number")
		}
		n, err := parseSafeJSONInteger(node.num)
		if err != nil {
			return TypedValue{}, err
		}
		lo, hi := integerBounds(field.Type)
		if n < lo || n > hi {
			return TypedValue{}, fmt.Errorf("integer value out of range")
		}
		return TypedValue{Type: field.Type, Kind: valueInteger, Integer: n}, nil
	case TypeFloat, TypeDouble:
		if node.kind != kindNumber {
			return TypedValue{}, fmt.Errorf("float value must be a JSON number")
		}
		f, err := parseFiniteFloat(node.num)
		if err != nil {
			return TypedValue{}, err
		}
		return TypedValue{Type: field.Type, Kind: valueFloat, Float: f}, nil
	case TypeVarchar, TypeText, TypeLongText:
		if node.kind != kindString {
			return TypedValue{}, fmt.Errorf("string value must be a JSON string")
		}
		if !utf8.ValidString(node.str) {
			return TypedValue{}, fmt.Errorf("invalid UTF-8")
		}
		if len(node.str) > maxBytes {
			return TypedValue{}, fmt.Errorf("string value exceeds byte limit")
		}
		// The 4096 limit is enforced on actual UTF-8 bytes, not runes. A JSON
		// Schema maxLength character bound never replaces this byte check.
		return TypedValue{Type: field.Type, Kind: valueString, Str: node.str}, nil
	case TypeDateTime:
		if node.kind != kindString {
			return TypedValue{}, fmt.Errorf("datetime value must be a string")
		}
		if !utf8.ValidString(node.str) || len(node.str) > maxBytes {
			return TypedValue{}, fmt.Errorf("datetime value invalid")
		}
		return TypedValue{Type: field.Type, Kind: valueString, Str: node.str}, nil
	default:
		return TypedValue{}, fmt.Errorf("unsupported field type")
	}
}

// validateTypedValue revalidates an existing TypedValue against the catalog
// field it will be bound to. DecodeQuery already enforces these rules, but
// TypedValue fields are exported and a caller could mutate the AST between
// decode and Compile; compilation must never bind an out-of-range integer,
// invalid UTF-8, mismatched type/kind or oversized string.
func validateTypedValue(v TypedValue, field Field, limits QueryLimits) error {
	maxBytes := limits.MaxValueBytes
	if maxBytes <= 0 || maxBytes > DefaultDSLValueMaxBytes {
		maxBytes = DefaultDSLValueMaxBytes
	}
	if v.Type != field.Type {
		return fmt.Errorf("typed value type mismatch")
	}
	switch field.Type {
	case TypeBigInt, TypeBigIntUnsigned, TypeDecimal:
		if v.Kind != valueString {
			return fmt.Errorf("decimal value kind mismatch")
		}
		if !utf8.ValidString(v.Str) || len(v.Str) > maxBytes {
			return fmt.Errorf("decimal value size invalid")
		}
		return validateDecimalString(v.Str, field)
	case TypeInt, TypeTinyInt:
		if v.Kind != valueInteger {
			return fmt.Errorf("integer value kind mismatch")
		}
		lo, hi := integerBounds(field.Type)
		if v.Integer < lo || v.Integer > hi {
			return fmt.Errorf("integer value out of range")
		}
		return nil
	case TypeFloat, TypeDouble:
		if v.Kind != valueFloat {
			return fmt.Errorf("float value kind mismatch")
		}
		if math.IsNaN(v.Float) || math.IsInf(v.Float, 0) {
			return fmt.Errorf("float value must be finite")
		}
		return nil
	case TypeVarchar, TypeText, TypeLongText, TypeDateTime:
		if v.Kind != valueString {
			return fmt.Errorf("string value kind mismatch")
		}
		if !utf8.ValidString(v.Str) || len(v.Str) > maxBytes {
			return fmt.Errorf("string value invalid")
		}
		return nil
	default:
		return fmt.Errorf("unsupported field type")
	}
}

// validateInValues revalidates every IN list value and rejects duplicates
// and mixed types after a possible AST mutation.
func validateInValues(values []TypedValue, field Field, limits QueryLimits) error {
	if len(values) == 0 || len(values) > limits.MaxInValues {
		return fmt.Errorf("invalid in value count")
	}
	seen := make(map[string]struct{}, len(values))
	for _, v := range values {
		if err := validateTypedValue(v, field, limits); err != nil {
			return err
		}
		key := typedValueKey(v)
		if _, dup := seen[key]; dup {
			return fmt.Errorf("duplicate in value")
		}
		seen[key] = struct{}{}
	}
	return nil
}

func integerBounds(t FieldType) (int64, int64) {
	switch t {
	case TypeTinyInt:
		return -128, 127
	case TypeInt:
		return math.MinInt32, math.MaxInt32
	default:
		return minInt53, maxInt53
	}
}

// parseSafeJSONInteger parses a JSON number literal that must be an integer
// within the safe integer range. Fractional or exponent-bearing literals are
// rejected outright.
func parseSafeJSONInteger(lit string) (int64, error) {
	if lit == "" || strings.ContainsAny(lit, ".eE") {
		return 0, fmt.Errorf("integer must not have fraction or exponent")
	}
	n, err := strconv.ParseInt(lit, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("integer out of range")
	}
	if n < minInt53 || n > maxInt53 {
		return 0, fmt.Errorf("integer exceeds safe range")
	}
	if strconv.FormatInt(n, 10) != lit {
		return 0, fmt.Errorf("non-canonical integer literal")
	}
	return n, nil
}

func parseFiniteFloat(lit string) (float64, error) {
	f, err := strconv.ParseFloat(lit, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid number")
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("number must be finite")
	}
	return f, nil
}

// validateDecimalString enforces canonical decimal string syntax for
// signed/unsigned bigint and DECIMAL(p,s):
//   - optional leading '-' only for signed/decimal types, never "-0"
//   - no '+', no leading zeros except the single "0"
//   - digits only otherwise; no exponent, whitespace or underscores
//   - range checks against int64/uint64 bounds or DECIMAL precision/scale.
func validateDecimalString(s string, field Field) error {
	if s == "" {
		return fmt.Errorf("empty decimal string")
	}
	body := s
	negative := false
	if s[0] == '-' {
		if field.Type == TypeBigIntUnsigned {
			return fmt.Errorf("unsigned value must not be negative")
		}
		negative = true
		body = s[1:]
		if body == "" || isZeroDecimalLiteral(body) {
			return fmt.Errorf("negative zero or empty is not canonical")
		}
	}
	if body == "" {
		return fmt.Errorf("empty decimal string")
	}
	intPart := body
	fracPart := ""
	if dot := strings.IndexByte(body, '.'); dot >= 0 {
		if field.Type != TypeDecimal {
			return fmt.Errorf("integer type must not contain a decimal point")
		}
		intPart = body[:dot]
		fracPart = body[dot+1:]
		if fracPart == "" {
			return fmt.Errorf("decimal string has empty scale")
		}
		if strings.IndexByte(fracPart, '.') >= 0 {
			return fmt.Errorf("multiple decimal points")
		}
	}
	if intPart == "" {
		return fmt.Errorf("decimal string has empty integer part")
	}
	if !allDigits(intPart) || (fracPart != "" && !allDigits(fracPart)) {
		return fmt.Errorf("decimal string contains non-digit characters")
	}
	if len(intPart) > 1 && intPart[0] == '0' {
		return fmt.Errorf("leading zeros are not canonical")
	}
	switch field.Type {
	case TypeBigInt:
		if fracPart != "" {
			return fmt.Errorf("bigint must not contain a decimal point")
		}
		if negative {
			if len(intPart) > 19 || (len(intPart) == 19 && intPart > "9223372036854775808") {
				return fmt.Errorf("bigint underflow")
			}
			return nil
		}
		if len(intPart) > 19 || (len(intPart) == 19 && intPart > "9223372036854775807") {
			return fmt.Errorf("bigint overflow")
		}
		return nil
	case TypeBigIntUnsigned:
		if len(intPart) > 20 || (len(intPart) == 20 && intPart > "18446744073709551615") {
			return fmt.Errorf("unsigned bigint overflow")
		}
		return nil
	case TypeDecimal:
		if field.Decimal == nil {
			return fmt.Errorf("decimal metadata missing")
		}
		if fracPart != "" && len(fracPart) > field.Decimal.Scale {
			return fmt.Errorf("decimal scale exceeds column scale")
		}
		intDigits := len(intPart)
		if intPart == "0" {
			intDigits = 0
		}
		if intDigits > field.Decimal.Precision-field.Decimal.Scale {
			return fmt.Errorf("decimal precision exceeds column precision")
		}
		return nil
	default:
		return fmt.Errorf("type does not accept decimal strings")
	}
}

// isZeroDecimalLiteral reports whether a non-signed digit literal has only
// zero digits in its integer part and (if present) all-zero fraction.
func isZeroDecimalLiteral(s string) bool {
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '.' {
			continue
		}
		if ch < '0' || ch > '9' {
			return false
		}
		if ch != '0' {
			return false
		}
	}
	return true
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
