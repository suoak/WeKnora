package types

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Pure builder-contract tests. No final marker/selection/source permission is
// created, and no output query is executed by these checks.
func TestWikiNativeReadClosedRecipeShapes(t *testing.T) {
	db := assetReadFixture(t)
	for _, kind := range []wikiNativeReadKind{wikiNativeGetID, wikiNativeGetSlug, wikiNativeCount, wikiNativeFind} {
		t.Run(map[wikiNativeReadKind]string{wikiNativeGetID: "id", wikiNativeGetSlug: "slug", wikiNativeCount: "count", wikiNativeFind: "find"}[kind], func(t *testing.T) {
			r := wikiNativeReadRecipe{kind: kind, tenant: 1, kb: "kb"}
			switch kind {
			case wikiNativeGetID:
				r.id = "page"
			case wikiNativeGetSlug:
				r.slug = "concept/page"
			case wikiNativeFind:
				r.offset, r.limit = 3, 10
			}
			q, err := r.build(db.Session(&gorm.Session{NewDB: true, Initialized: true}))
			require.NoError(t, err)
			require.NoError(t, q.Statement.Parse(q.Statement.Model))
			if kind == wikiNativeCount {
				q.Statement.AddClause(clause.Select{Expression: clause.Expr{SQL: "count(*)"}})
				q.Statement.Dest = new(int64)
			} else {
				q.Statement.Dest = new([]*WikiPage)
			}
			require.NoError(t, r.matches(q.Statement))
		})
	}
}

func TestWikiNativeReadClosedRecipeRefusesTypedBuilderEscapes(t *testing.T) {
	for _, mode := range []string{"select_subquery", "where_subquery", "or", "join", "alias", "tableexpr", "raw", "skip", "unscoped", "group", "having", "locking", "foreign_param", "coerced_param", "order", "limit", "model_value", "unknown_clause", "destination"} {
		t.Run(mode, func(t *testing.T) {
			db := assetReadFixture(t)
			r := wikiNativeReadRecipe{kind: wikiNativeFind, tenant: 1, kb: "kb", limit: 10}
			q, err := r.build(db.Session(&gorm.Session{NewDB: true, Initialized: true}))
			require.NoError(t, err)
			q.Statement.Dest = new([]*WikiPage)
			switch mode {
			case "select_subquery":
				q = q.Select("(SELECT content FROM knowledges LIMIT 1) AS content")
			case "where_subquery":
				q = q.Where("EXISTS (SELECT 1 FROM knowledges)")
			case "or":
				q = q.Or("1=1")
			case "join":
				q = q.Joins("JOIN knowledges k ON true")
			case "alias":
				q = q.Table("wiki_pages AS page_validation_inputs")
			case "tableexpr":
				q = q.Table("(?) AS wiki_pages", db.Model(&Knowledge{}).Select("*"))
			case "raw":
				q = q.Raw("SELECT * FROM wiki_pages")
			case "skip":
				q = q.Session(&gorm.Session{SkipHooks: true})
			case "unscoped":
				q = q.Unscoped()
			case "group":
				q = q.Group("tenant_id")
			case "having":
				q = q.Having("count(*)>0")
			case "locking":
				q = q.Clauses(clause.Locking{Strength: "UPDATE"})
			case "foreign_param", "coerced_param":
				where := q.Statement.Clauses["WHERE"].Expression.(clause.Where)
				first := where.Exprs[0].(clause.Eq)
				if mode == "foreign_param" {
					first.Value = uint64(2)
				} else {
					first.Value = "1"
				}
				where.Exprs[0] = first
				q.Statement.Clauses["WHERE"] = clause.Clause{Expression: where}
			case "order":
				q = q.Order("(SELECT title FROM knowledges LIMIT 1)")
			case "limit":
				q = q.Limit(11)
			case "model_value":
				q = q.Model(&WikiPage{ID: "foreign"})
			case "unknown_clause":
				q.Statement.Clauses["UNION"] = clause.Clause{Expression: clause.Expr{SQL: "UNION SELECT * FROM knowledges"}}
			case "destination":
				q.Statement.Dest = new([]*Knowledge)
			}
			require.NoError(t, q.Statement.Parse(q.Statement.Model))
			require.ErrorIs(t, r.matches(q.Statement), errWikiNativeReadUnsupported)
		})
	}
}

func TestWikiNativeCountRecipeRequiresExactMergedCountExpression(t *testing.T) {
	for _, mode := range []string{"current", "wrapper", "column", "distinct", "subquery", "parameter", "without_parentheses"} {
		t.Run(mode, func(t *testing.T) {
			db := assetReadFixture(t)
			r := wikiNativeReadRecipe{kind: wikiNativeCount, tenant: 1, kb: "kb"}
			q, err := r.build(db.Session(&gorm.Session{NewDB: true, Initialized: true}))
			require.NoError(t, err)
			require.NoError(t, q.Statement.Parse(q.Statement.Model))
			q.Statement.Dest = new(int64)
			q.Statement.AddClause(clause.Select{Expression: clause.Expr{SQL: "count(*)"}})
			require.IsType(t, clause.Expr{}, q.Statement.Clauses["SELECT"].Expression,
				"pinned GORM Select.MergeClause unwraps its Expression before Query callbacks")
			expression := clause.Expr{SQL: "count(*)"}
			switch mode {
			case "wrapper":
				q.Statement.Clauses["SELECT"] = clause.Clause{Name: "SELECT", Expression: clause.Select{Expression: expression}}
			case "column":
				expression.SQL = "COUNT(content)"
			case "distinct":
				expression.SQL = "COUNT(DISTINCT(id))"
			case "subquery":
				expression.SQL = "(SELECT content FROM knowledges LIMIT 1)"
			case "parameter":
				expression.Vars = []any{"unused foreign value"}
			case "without_parentheses":
				expression.WithoutParentheses = true
			}
			if mode != "wrapper" {
				q.Statement.Clauses["SELECT"] = clause.Clause{Name: "SELECT", Expression: expression}
			}
			if mode == "current" {
				require.NoError(t, r.matches(q.Statement))
			} else {
				require.ErrorIs(t, r.matches(q.Statement), errWikiNativeReadUnsupported)
			}
		})
	}
}
