// Package wikiref shares the persisted Wiki source identity format. It provides
// no authorization or lifecycle bypass capability.
package wikiref

import (
	"errors"
	"regexp"
	"strings"
)

var sqlAlias = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Parse accepts both bare knowledge IDs and the legacy ID|title format.
func Parse(ref string) (string, string) {
	ref = strings.TrimSpace(ref)
	before, after, _ := strings.Cut(ref, "|")
	return strings.TrimSpace(before), strings.TrimSpace(after)
}

// KnowledgeIDSQL normalizes a server-owned JSON iterator alias. The Unicode
// whitespace list matches strings.TrimSpace, including non-ASCII legacy data.
// Only identifiers are accepted; expressions or client SQL cannot be passed.
func KnowledgeIDSQL(dialect, alias string) (string, error) {
	if !sqlAlias.MatchString(alias) {
		return "", errors.New("invalid Wiki source SQL alias")
	}
	const whitespace = "9,10,11,12,13,32,133,160,5760,8192,8193,8194,8195," +
		"8196,8197,8198,8199,8200,8201,8202,8232,8233,8239,8287,12288"
	switch dialect {
	case "postgres":
		chars := "chr(" + strings.ReplaceAll(whitespace, ",", ")||chr(") + ")"
		return "btrim(split_part(" + alias + ".id,'|',1)," + chars + ")", nil
	case "sqlite":
		value := alias + ".value"
		prefix := "CASE WHEN instr(" + value + ",'|')>0 THEN substr(" + value +
			",1,instr(" + value + ",'|')-1) ELSE " + value + " END"
		return "trim(" + prefix + ",char(" + whitespace + "))", nil
	default:
		return "", errors.New("unsupported Wiki source SQL dialect")
	}
}
