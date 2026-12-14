package types

import (
	"regexp"
	"strconv"
	"strings"

	"gorm.io/gorm"
)

var assetSQLIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// assetQueryScope resolves simple GORM table expressions, including quoted
// aliases and schema qualifiers. It does not rewrite raw SQL or subqueries;
// those callers must use the explicit lifecycle predicates and output checks.
func assetQueryScope(tx *gorm.DB) (string, string) {
	table, alias := resourceQueryIdentity(tx)
	if table == "" {
		return "", ""
	}
	var quoted strings.Builder
	tx.QuoteTo(&quoted, alias)
	return table, quoted.String()
}

// resourceQueryIdentity is shared by lifecycle, private-KB and source guards.
// It returns an unquoted alias for clause.Column, never caller SQL fragments.
func resourceQueryIdentity(tx *gorm.DB) (string, string) {
	statement := tx.Statement
	if statement == nil {
		return "", ""
	}
	table, alias := statement.Table, statement.Table
	if expression := statement.TableExpr; expression != nil {
		if len(expression.Vars) != 0 {
			return "", ""
		}
		parts := strings.Fields(expression.SQL)
		if len(parts) < 1 || len(parts) > 3 || (len(parts) == 3 && !strings.EqualFold(parts[1], "AS")) {
			return "", ""
		}
		qualified := strings.Split(parts[0], ".")
		if len(qualified) > 2 {
			return "", ""
		}
		for _, part := range qualified {
			value, ok := assetIdentifier(part)
			if !ok {
				return "", ""
			}
			table = value
		}
		alias = table
		if len(parts) > 1 {
			var ok bool
			alias, ok = assetIdentifier(parts[len(parts)-1])
			if !ok {
				return "", ""
			}
		}
	}
	if tx.Name() == "sqlite" {
		table = strings.ToLower(table)
	}
	switch table {
	case "knowledge_bases", "knowledges", "chunks", "wiki_pages", "wiki_page_revisions",
		"wiki_folders", "wiki_page_issues", "lite_embeddings":
	default:
		if !strings.HasPrefix(table, "embeddings") {
			return "", ""
		}
	}
	if !assetSQLIdentifier.MatchString(alias) {
		return "", ""
	}
	return table, alias
}

func assetIdentifier(value string) (string, bool) {
	quoted := len(value) >= 2 && (value[0] == '"' || value[0] == '`') && value[0] == value[len(value)-1]
	if quoted {
		value = value[1 : len(value)-1]
	}
	if !assetSQLIdentifier.MatchString(value) {
		return "", false
	}
	if !quoted {
		value = strings.ToLower(value)
	}
	return value, true
}

// Internal aliases cannot shadow the outer alias, including on SQLite where
// quoted names remain case insensitive. Keep generated names below PG's limit.
func assetPredicatePrefix(qualifier string) string {
	qualifier = strings.ToLower(qualifier)
	for n := 0; ; n++ {
		prefix := "__kh" + strconv.Itoa(n)
		if !strings.Contains(qualifier, prefix) {
			return prefix
		}
	}
}
