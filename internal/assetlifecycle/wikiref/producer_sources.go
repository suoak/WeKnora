package wikiref

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"unicode/utf8"

	"encoding/json"
)

// Producer-source closure bounds grounded in existing migrations and issuers:
// - knowledges.id / wiki_mcp_provenance.page_id: VARCHAR(36) (000000_init, 003037_personal_dynamic_wiki)
// - wiki_mcp_provenance.source_versions: TEXT NOT NULL bounded at 256 KiB (wiki_asset_metadata_physical, wikiSelectedSealSources)
// - source entry cap: 2048 unique keys (selectWikiInputsWithin, lockWikiAssetAuthority, ParseWikiAssetMetadataReceipt)
// - version value format: 64 lowercase hex SHA-256 emitted by wikiDigest
const (
	ProducerSourcesMaxBytes     = 256 << 10
	ProducerSourcesMaxKeys      = 2048
	ProducerSourceIDMaxBytes    = 36
	ProducerSourceVersionHexLen = 64
	ManualProofKey              = "knowhub:manual-page:v1"
)

// ErrInvalidProducerSources indicates malformed, duplicate, oversized, or
// schema-invalid wiki_mcp_provenance.source_versions data.
var ErrInvalidProducerSources = errors.New("invalid Wiki producer source closure")

// ParseProducerSources strictly parses wiki_mcp_provenance.source_versions.
// It rejects non-UTF-8 text, raw NUL bytes, escaped NUL (\u0000), JSON UTF-16
// surrogate escapes (\uD800..\uDFFF), oversized payloads, non-objects, empty
// objects, duplicate keys, trailing tokens, keys outside 1..36 UTF-8 bytes,
// key counts above 2048, and values that are not 64-character lowercase hex
// strings.
func ParseProducerSources(raw string) (map[string]string, error) {
	if len(raw) == 0 || len(raw) > ProducerSourcesMaxBytes || !utf8.ValidString(raw) || strings.IndexByte(raw, 0) >= 0 {
		return nil, ErrInvalidProducerSources
	}
	if err := rejectForbiddenJSONEscapes(raw); err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return nil, ErrInvalidProducerSources
	}
	out := map[string]string{}
	for decoder.More() {
		keyTok, err := decoder.Token()
		if err != nil {
			return nil, ErrInvalidProducerSources
		}
		id, ok := keyTok.(string)
		if !ok || id == "" || len(id) > ProducerSourceIDMaxBytes || len(out) >= ProducerSourcesMaxKeys ||
			strings.IndexByte(id, 0) >= 0 {
			return nil, ErrInvalidProducerSources
		}
		if _, dup := out[id]; dup {
			return nil, ErrInvalidProducerSources
		}
		valTok, err := decoder.Token()
		if err != nil {
			return nil, ErrInvalidProducerSources
		}
		version, ok := valTok.(string)
		if !ok || !IsLowerHex64(version) {
			return nil, ErrInvalidProducerSources
		}
		out[id] = version
	}
	end, err := decoder.Token()
	if err != nil || end != json.Delim('}') || len(out) == 0 {
		return nil, ErrInvalidProducerSources
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, ErrInvalidProducerSources
	}
	return out, nil
}

// rejectForbiddenJSONEscapes enforces uniform deny parity with PostgreSQL and
// SQLite SQL guards: rejects escaped NUL (\u0000) and all UTF-16 surrogate
// escapes (\uD800..\uDFFF, both lone and paired) inside JSON string literals.
// Go's json.Marshal encodes supplementary Unicode as raw UTF-8, never \uDxxx.
func rejectForbiddenJSONEscapes(raw string) error {
	inString := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if !inString {
			if c == '"' {
				inString = true
			}
			continue
		}
		if c == '"' {
			inString = false
			continue
		}
		if c != '\\' {
			continue
		}
		i++
		if i >= len(raw) {
			return ErrInvalidProducerSources
		}
		if raw[i] != 'u' {
			continue
		}
		if i+4 >= len(raw) {
			return ErrInvalidProducerSources
		}
		var code uint16
		for j := 1; j <= 4; j++ {
			d := raw[i+j]
			var v uint16
			switch {
			case d >= '0' && d <= '9':
				v = uint16(d - '0')
			case d >= 'a' && d <= 'f':
				v = uint16(d-'a') + 10
			case d >= 'A' && d <= 'F':
				v = uint16(d-'A') + 10
			default:
				return ErrInvalidProducerSources
			}
			code = (code << 4) | v
		}
		if code == 0 || (code >= 0xD800 && code <= 0xDFFF) {
			return ErrInvalidProducerSources
		}
		i += 4
	}
	return nil
}

// IsLowerHex64 reports whether s is a 64-byte lowercase hexadecimal digest.
func IsLowerHex64(s string) bool {
	if len(s) != ProducerSourceVersionHexLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// SortedProducerSourceIDs returns sorted keys for deterministic verification.
func SortedProducerSourceIDs(sources map[string]string) []string {
	ids := make([]string, 0, len(sources))
	for id := range sources {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func producerQualifier(qualifier string) (string, string, error) {
	identifier := qualifier
	if len(identifier) >= 2 && (identifier[0] == '"' || identifier[0] == '`') &&
		identifier[0] == identifier[len(identifier)-1] {
		identifier = identifier[1 : len(identifier)-1]
	}
	if !sqlAlias.MatchString(identifier) {
		return "", "", errors.New("invalid Wiki producer source qualifier")
	}
	prefix := "__wiki_prod"
	for strings.Contains(strings.ToLower(identifier), prefix) {
		prefix += "x"
	}
	return qualifier, prefix, nil
}

// ProducerSourcesValidSQL emits a non-null boolean SQL expression checking
// exact parity with ParseProducerSources.
//
// Capability detection MUST run in Go before calling this builder:
// - PostgreSQL softJSON=true emits CASE-guarded pg_catalog.pg_input_is_valid;
// - PostgreSQL softJSON=false NEVER mentions pg_input_is_valid or JSON casts;
// - SQLite softJSON=true emits CASE-guarded JSON1 predicates;
// - SQLite softJSON=false NEVER mentions json_valid/json_type/json_each.
func ProducerSourcesValidSQL(dialect, provQualifier string, softJSON bool) (string, error) {
	q, prefix, err := producerQualifier(provQualifier)
	if err != nil {
		return "", err
	}
	col := q + ".source_versions"
	switch dialect {
	case "postgres":
		if !softJSON {
			return "false", nil
		}
		// Double-CASE prevents jsonb/json parse errors AND prevents
		// jsonb_object_keys/json_each/jsonb_each from running on non-objects
		// regardless of PostgreSQL planner predicate ordering. Stripping '\\'
		// pairs preserves exact backslash parity before rejecting \u0000 and
		// UTF-16 surrogate escapes (\uD800..\uDFFF) uniformly across PG/SQLite/Go.
		return fmt.Sprintf(`CASE WHEN %[1]s IS NOT NULL
 AND octet_length(%[1]s) BETWEEN 1 AND %[3]d
 AND pg_catalog.pg_input_is_valid(%[1]s,'jsonb')
 AND pg_catalog.pg_input_is_valid(%[1]s,'json')
 AND replace(lower(%[1]s),'\\','') !~ '\\u(0000|d[89a-f][0-9a-f]{2})'
THEN CASE WHEN jsonb_typeof((%[1]s)::jsonb)='object' THEN (
 (SELECT count(*) FROM jsonb_object_keys((%[1]s)::jsonb)) BETWEEN 1 AND %[4]d
 AND (SELECT count(*) FROM json_each((%[1]s)::json))=(SELECT count(*) FROM jsonb_object_keys((%[1]s)::jsonb))
 AND NOT EXISTS(
  SELECT 1 FROM jsonb_each((%[1]s)::jsonb) %[2]ssv
  WHERE %[2]ssv.key=''
   OR octet_length(%[2]ssv.key)>%[5]d
   OR jsonb_typeof(%[2]ssv.value)<>'string'
   OR octet_length(%[2]ssv.value #>> '{}')<>%[6]d
   OR ((%[2]ssv.value #>> '{}') !~ '^[0-9a-f]{%[6]d}$')
 )
) ELSE false END ELSE false END`,
			col, prefix, ProducerSourcesMaxBytes, ProducerSourcesMaxKeys, ProducerSourceIDMaxBytes, ProducerSourceVersionHexLen), nil
	case "sqlite":
		if !softJSON {
			return "0", nil
		}
		// Reject raw NUL and impossible UTF-8 lead bytes (C0, C1, F5..FF) in
		// BLOB form, plus escaped NUL (\u0000) and UTF-16 surrogate escapes
		// (\uD800..\uDFFF) after stripping '\\' pairs for exact PG/Go parity.
		return fmt.Sprintf(`CASE WHEN %[1]s IS NOT NULL
 AND typeof(%[1]s)='text'
 AND length(CAST(%[1]s AS BLOB)) BETWEEN 1 AND %[3]d
 AND instr(CAST(%[1]s AS BLOB),x'00')=0
 AND instr(CAST(%[1]s AS BLOB),x'c0')=0
 AND instr(CAST(%[1]s AS BLOB),x'c1')=0
 AND instr(CAST(%[1]s AS BLOB),x'f5')=0
 AND instr(CAST(%[1]s AS BLOB),x'f6')=0
 AND instr(CAST(%[1]s AS BLOB),x'f7')=0
 AND instr(CAST(%[1]s AS BLOB),x'f8')=0
 AND instr(CAST(%[1]s AS BLOB),x'f9')=0
 AND instr(CAST(%[1]s AS BLOB),x'fa')=0
 AND instr(CAST(%[1]s AS BLOB),x'fb')=0
 AND instr(CAST(%[1]s AS BLOB),x'fc')=0
 AND instr(CAST(%[1]s AS BLOB),x'fd')=0
 AND instr(CAST(%[1]s AS BLOB),x'fe')=0
 AND instr(CAST(%[1]s AS BLOB),x'ff')=0
 AND replace(lower(%[1]s),'\\','') NOT GLOB '*\u0000*'
 AND replace(lower(%[1]s),'\\','') NOT GLOB '*\ud[89a-f][0-9a-f][0-9a-f]*'
 AND json_valid(%[1]s)=1
 AND json_type(%[1]s)='object'
THEN (
 (SELECT count(*) FROM json_each(%[1]s) %[2]ssv) BETWEEN 1 AND %[4]d
 AND (SELECT count(*) FROM json_each(%[1]s) %[2]ssv)=(SELECT count(DISTINCT %[2]ssv.key) FROM json_each(%[1]s) %[2]ssv)
 AND NOT EXISTS(
  SELECT 1 FROM json_each(%[1]s) %[2]ssv
  WHERE %[2]ssv.key=''
   OR instr(CAST(%[2]ssv.key AS BLOB),x'00')<>0
   OR length(CAST(%[2]ssv.key AS BLOB))>%[5]d
   OR %[2]ssv.type<>'text'
   OR length(CAST(%[2]ssv.value AS BLOB))<>%[6]d
   OR %[2]ssv.value GLOB '*[^0-9a-f]*'
 )
) ELSE 0 END`,
			col, prefix, ProducerSourcesMaxBytes, ProducerSourcesMaxKeys, ProducerSourceIDMaxBytes, ProducerSourceVersionHexLen), nil
	default:
		return "", errors.New("unsupported Wiki producer source dialect")
	}
}

// ProducerSourcesSafeObjectSQL returns a planner-safe JSON object expression
// for provQualifier.source_versions that yields '{}' instead of raising a
// cast/type error on invalid rows. Callers MUST still gate visibility with
// ProducerSourcesValidSQL so invalid rows are never treated as empty grants.
func ProducerSourcesSafeObjectSQL(dialect, provQualifier string, softJSON bool) (string, error) {
	q, _, err := producerQualifier(provQualifier)
	if err != nil {
		return "", err
	}
	col := q + ".source_versions"
	switch dialect {
	case "postgres":
		if !softJSON {
			return "", errors.New("soft JSON capability required for PostgreSQL producer source expansion")
		}
		return fmt.Sprintf(`CASE WHEN %[1]s IS NOT NULL
 AND octet_length(%[1]s) BETWEEN 1 AND %[2]d
 AND pg_catalog.pg_input_is_valid(%[1]s,'jsonb')
THEN CASE WHEN jsonb_typeof((%[1]s)::jsonb)='object' THEN (%[1]s)::jsonb ELSE '{}'::jsonb END
ELSE '{}'::jsonb END`, col, ProducerSourcesMaxBytes), nil
	case "sqlite":
		if !softJSON {
			return "", errors.New("JSON1 capability required for SQLite producer source expansion")
		}
		return fmt.Sprintf(`CASE WHEN %[1]s IS NOT NULL
 AND typeof(%[1]s)='text'
 AND length(CAST(%[1]s AS BLOB)) BETWEEN 1 AND %[2]d
 AND json_valid(%[1]s)=1
 AND json_type(%[1]s)='object'
THEN %[1]s ELSE '{}' END`, col, ProducerSourcesMaxBytes), nil
	default:
		return "", errors.New("unsupported Wiki producer source dialect")
	}
}

// ProducerSourcesContainsKeySQL returns a non-null boolean SQL expression
// testing whether provQualifier.source_versions is strictly valid AND contains
// the bound parameter key. Never skips maps merely because ManualProofKey is
// also present. When softJSON is false, emits constant false with no unavailable
// function references (callers must fall back to Go ParseProducerSources).
func ProducerSourcesContainsKeySQL(dialect, provQualifier string, softJSON bool) (string, error) {
	valid, err := ProducerSourcesValidSQL(dialect, provQualifier, softJSON)
	if err != nil {
		return "", err
	}
	if !softJSON {
		return valid, nil
	}
	_, prefix, err := producerQualifier(provQualifier)
	if err != nil {
		return "", err
	}
	safeObj, err := ProducerSourcesSafeObjectSQL(dialect, provQualifier, true)
	if err != nil {
		return "", err
	}
	switch dialect {
	case "postgres":
		// Use jsonb_exists rather than the '?' operator so GORM does not
		// rewrite the operator as a bind placeholder.
		return fmt.Sprintf(`CASE WHEN (%s) THEN jsonb_exists((%s),?) ELSE false END`, valid, safeObj), nil
	case "sqlite":
		return fmt.Sprintf(`CASE WHEN (%s) THEN EXISTS(SELECT 1 FROM json_each(%s) %sk WHERE %sk.key=?) ELSE 0 END`,
			valid, safeObj, prefix, prefix), nil
	default:
		return "", errors.New("unsupported Wiki producer source dialect")
	}
}

// ProducerSourcesEachKeySQL returns the FROM iterator clause and key column
// expression to enumerate every sealed source key when softJSON is true.
// Both PG and SQLite wrap the input in ProducerSourcesSafeObjectSQL so planner
// evaluation cannot throw on invalid rows; callers MUST combine this with
// ProducerSourcesValidSQL so invalid/empty/duplicate maps fail closed.
func ProducerSourcesEachKeySQL(dialect, provQualifier, iterAlias string, softJSON bool) (string, string, error) {
	if !sqlAlias.MatchString(iterAlias) {
		return "", "", errors.New("invalid Wiki producer source iterator alias")
	}
	safeObj, err := ProducerSourcesSafeObjectSQL(dialect, provQualifier, softJSON)
	if err != nil {
		return "", "", err
	}
	switch dialect {
	case "postgres":
		return fmt.Sprintf("jsonb_object_keys(%s) %s(id)", safeObj, iterAlias), iterAlias + ".id", nil
	case "sqlite":
		return fmt.Sprintf("json_each(%s) %s", safeObj, iterAlias), iterAlias + ".key", nil
	default:
		return "", "", errors.New("unsupported Wiki producer source dialect")
	}
}
