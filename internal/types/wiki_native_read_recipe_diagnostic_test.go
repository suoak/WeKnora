package types

import (
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Diagnostic ONLY for the preserved 0e599 canonical-shape regression. This
// prints fixed code/metadata identities, never SQL, bound values or row data.
// All original acceptance and adversarial assertions remain unchanged.
func TestWikiNativeRecipeDiagnosesCanonicalBuilderBaseline(t *testing.T) {
	db := assetReadFixture(t)
	r := wikiNativeReadRecipe{kind: wikiNativeFind, tenant: 1, kb: "kb", limit: 10}
	q, err := r.build(db.Session(&gorm.Session{NewDB: true, Initialized: true}))
	require.NoError(t, err)
	require.NoError(t, q.Statement.Parse(q.Statement.Model))
	q.Statement.Dest = new([]*WikiPage)
	expected := (sqlite.Dialector{}).ClauseBuilders()
	t.Logf("canonical parameter_valid=%t pinned_builders=%t dialect_type=%T actual_builders=%d fixed_builders=%d build_clauses_count=%d",
		r.valid(), wikiNativePinnedBuilders(q.Statement), q.Dialector, len(q.ClauseBuilders), len(expected), len(q.Statement.BuildClauses))
	for _, name := range []string{"INSERT", "LIMIT", "FOR"} {
		actual, fixed := q.ClauseBuilders[name], expected[name]
		if actual == nil || fixed == nil {
			t.Logf("fixed_builder=%s actual_nil=%t fixed_nil=%t", name, actual == nil, fixed == nil)
			continue
		}
		a, b := reflect.ValueOf(actual).Pointer(), reflect.ValueOf(fixed).Pointer()
		af, bf := runtime.FuncForPC(a), runtime.FuncForPC(b)
		require.NotNil(t, af)
		require.NotNil(t, bf)
		afile, aline := af.FileLine(a)
		bfile, bline := bf.FileLine(b)
		t.Logf("fixed_builder=%s code_equal=%t actual_symbol=%s actual_source=%s:%d fixed_symbol=%s fixed_source=%s:%d",
			name, a == b, af.Name(), filepath.Base(afile), aline, bf.Name(), filepath.Base(bfile), bline)
	}
	for _, name := range []string{"WHERE", "ORDER BY", "LIMIT"} {
		current, present := q.Statement.Clauses[name]
		t.Logf("fixed_clause=%s present=%t canonical_name=%q expression_type=%T builder=%t before=%t after_name=%t after=%t",
			name, present, current.Name, current.Expression, current.Builder != nil,
			current.BeforeExpression != nil, current.AfterNameExpression != nil, current.AfterExpression != nil)
	}
	where, ok := q.Statement.Clauses["WHERE"].Expression.(clause.Where)
	t.Logf("where_type_ok=%t where_terms=%d table_exact=%t table_expr=%t model_zero=%t destination_exact=%t",
		ok, len(where.Exprs), q.Statement.Table == "wiki_pages", q.Statement.TableExpr != nil,
		reflect.ValueOf(q.Statement.Model).Elem().IsZero(), reflect.TypeOf(q.Statement.Dest) == reflect.TypeOf(new([]*WikiPage)))
	require.True(t, wikiNativePinnedBuilders(q.Statement), "isolate the pinned-builder predicate independently of clause/recipe checks")
	require.NoError(t, r.matches(q.Statement), "legitimate canonical shape must remain accepted")
}
