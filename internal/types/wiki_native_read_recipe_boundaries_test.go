package types

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestWikiNativeRecipeParameterBoundaries(t *testing.T) {
	for _, field := range []string{"kb", "id", "slug"} {
		for _, test := range []struct{ name, value string }{
			{"nul", "a\x00b"},
			{"tab", "a\tb"},
			{"newline", "a\nb"},
			{"c0", "a\x01b"},
			{"del", "a\x7fb"},
			{"c1", "a\u0085b"},
			{"space", "a b"},
			{"no_break_space", "a\u00a0b"},
			{"line_separator", "a\u2028b"},
			{"paragraph_separator", "a\u2029b"},
			{"zero_width", "a\u200bb"},
			{"bom", "a\ufeffb"},
			{"invalid_utf8", "a\xffb"},
			{"empty", ""},
			{"oversize", strings.Repeat("x", 256)},
		} {
			t.Run(field+"/"+test.name, func(t *testing.T) {
				r := wikiNativeReadRecipe{kind: wikiNativeGetID, tenant: 1, kb: "kb", id: "page"}
				switch field {
				case "kb":
					r.kb = test.value
				case "id":
					r.id = test.value
				case "slug":
					r.kind, r.id, r.slug = wikiNativeGetSlug, "", test.value
				}
				require.False(t, r.valid(), "invalid values are refused, never normalized")
			})
		}
	}
	for _, value := range []string{"UUID-123_abc", strings.Repeat("x", 36)} {
		require.True(t, (wikiNativeReadRecipe{kind: wikiNativeGetID, tenant: 1, kb: value, id: value}).valid())
	}
	for _, value := range []string{"dot.id", "path/id", "中文", "quote'id", strings.Repeat("x", 37)} {
		require.False(t, wikiNativeIdentifier(value))
	}
	for _, value := range []string{"concept/page", "概念/数据_版本-1.2", "concept/é", "concept/e\u0301", strings.Repeat("x", 255)} {
		r := wikiNativeReadRecipe{kind: wikiNativeGetSlug, tenant: 1, kb: "kb", slug: value}
		require.True(t, r.valid())
		require.Equal(t, value, r.where()[2].(clause.Eq).Value, "binding preserves exact source spelling")
	}
}

func TestWikiNativeRecipeRejectsClauseMetadata(t *testing.T) {
	for _, name := range []string{"WHERE", "ORDER BY", "LIMIT", "SELECT"} {
		for _, mode := range []string{"builder", "before", "after_name", "after", "name"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				db := assetReadFixture(t)
				r := wikiNativeReadRecipe{kind: wikiNativeFind, tenant: 1, kb: "kb", limit: 10}
				if name == "SELECT" {
					r.kind, r.limit = wikiNativeCount, 0
				}
				q, err := r.build(db.Session(&gorm.Session{NewDB: true, Initialized: true}))
				require.NoError(t, err)
				require.NoError(t, q.Statement.Parse(q.Statement.Model))
				q.Statement.Dest = new([]*WikiPage)
				if name == "SELECT" {
					q.Statement.Dest = new(int64)
					q.Statement.AddClause(clause.Select{Expression: clause.Expr{SQL: "count(*)"}})
				}
				require.NoError(t, r.matches(q.Statement))
				current := q.Statement.Clauses[name]
				switch mode {
				case "builder":
					current.Builder = func(clause.Clause, clause.Builder) { t.Fatal("custom builder must not execute") }
				case "before":
					current.BeforeExpression = clause.Expr{SQL: "unsupported"}
				case "after_name":
					current.AfterNameExpression = clause.Expr{SQL: "unsupported"}
				case "after":
					current.AfterExpression = clause.Expr{SQL: "unsupported"}
				case "name":
					current.Name = "unsupported"
				}
				q.Statement.Clauses[name] = current
				require.ErrorIs(t, r.matches(q.Statement), errWikiNativeReadUnsupported)
			})
		}
	}
}

func TestWikiNativeRecipePinsExistingDialectBuilders(t *testing.T) {
	for _, mode := range []string{"pinned", "empty", "nil_limit", "foreign_limit", "foreign_insert", "extra_where", "extra_select", "build_order", "build_missing_where", "nil_destination"} {
		t.Run(mode, func(t *testing.T) {
			db := assetReadFixture(t)
			r := wikiNativeReadRecipe{kind: wikiNativeFind, tenant: 1, kb: "kb", limit: 10}
			q, err := r.build(db.Session(&gorm.Session{NewDB: true, Initialized: true}))
			require.NoError(t, err)
			require.NoError(t, q.Statement.Parse(q.Statement.Model))
			q.Statement.Dest = new([]*WikiPage)
			require.Contains(t, q.ClauseBuilders, "LIMIT", "the real pinned SQLite driver has nonempty legitimate builders")
			switch mode {
			case "empty":
				q.Config.ClauseBuilders = map[string]clause.ClauseBuilder{}
			case "nil_limit":
				q.Config.ClauseBuilders["LIMIT"] = nil
			case "foreign_limit", "foreign_insert", "extra_where", "extra_select":
				key := map[string]string{"foreign_limit": "LIMIT", "foreign_insert": "INSERT", "extra_where": "WHERE", "extra_select": "SELECT"}[mode]
				q.Config.ClauseBuilders[key] = func(clause.Clause, clause.Builder) { t.Fatal("custom dialect builder must not execute") }
			case "build_order":
				q.Statement.BuildClauses = []string{"SELECT", "WHERE", "FROM", "GROUP BY", "ORDER BY", "LIMIT", "FOR"}
			case "build_missing_where":
				q.Statement.BuildClauses = []string{"SELECT", "FROM", "LIMIT"}
			case "nil_destination":
				q.Statement.Dest = (*[]*WikiPage)(nil)
			}
			if mode == "pinned" {
				require.NoError(t, r.matches(q.Statement))
			} else {
				require.ErrorIs(t, r.matches(q.Statement), errWikiNativeReadUnsupported)
			}
		})
	}
}
