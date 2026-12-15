package wikiref

import (
	"errors"
	"fmt"
	"strings"
)

// SourceArraySQL preserves legacy null/empty references and returns SQL NULL
// for invalid proof shapes. Callers must exclude SQL NULL from visible pages.
// The qualifier must be one server-owned identifier, optionally quoted.
func SourceArraySQL(dialect, qualifier string) (string, error) {
	identifier := qualifier
	if len(identifier) >= 2 && (identifier[0] == '"' || identifier[0] == '`') &&
		identifier[0] == identifier[len(identifier)-1] {
		identifier = identifier[1 : len(identifier)-1]
	}
	if !sqlAlias.MatchString(identifier) {
		return "", errors.New("invalid Wiki source array qualifier")
	}
	prefix := "__wiki_source"
	for strings.Contains(strings.ToLower(identifier), prefix) {
		prefix += "x"
	}
	column := qualifier + ".source_refs"
	switch dialect {
	case "postgres":
		column += "::jsonb"
		return fmt.Sprintf(`CASE WHEN %[1]s IS NULL OR %[1]s='null'::jsonb THEN '[]'::jsonb
WHEN jsonb_typeof(%[1]s)='array' THEN CASE WHEN NOT EXISTS(
SELECT 1 FROM jsonb_array_elements(%[1]s) %[2]s(value)
WHERE jsonb_typeof(%[2]s.value)<>'string') THEN %[1]s END END`, column, prefix), nil
	case "sqlite":
		return fmt.Sprintf(`CASE WHEN %[1]s IS NULL THEN '[]' WHEN json_valid(%[1]s) THEN
CASE WHEN json_type(%[1]s)='null' THEN '[]' WHEN json_type(%[1]s)='array' THEN CASE WHEN NOT EXISTS(
SELECT 1 FROM json_each(%[1]s) %[2]s WHERE %[2]s.type<>'text') THEN %[1]s END END END`, column, prefix), nil
	default:
		return "", errors.New("unsupported Wiki source array dialect")
	}
}
