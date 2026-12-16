package types

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func wikiNativeForeignPackageBuilder(clause.Clause, clause.Builder) {
	panic("a foreign builder must never be invoked by origin checking")
}

func wikiNativeCopyBuilders(source map[string]clause.ClauseBuilder) map[string]clause.ClauseBuilder {
	result := make(map[string]clause.ClauseBuilder, len(source))
	for name, builder := range source {
		result[name] = builder
	}
	return result
}

func TestWikiNativeBuiltinOriginUsesRealInstalledDependency(t *testing.T) {
	db := assetReadFixture(t)
	for range 3 {
		require.True(t, wikiNativeSQLiteBuiltinMap(db.ClauseBuilders),
			"real initialized pinned dependency must pass independently of fresh inlined PC differences")
	}
	require.Len(t, db.ClauseBuilders, 3)
}

func TestWikiNativeBuiltinOriginRejectsKeySwapsAndForeignFunctions(t *testing.T) {
	for _, mode := range []string{"swap_insert_limit", "swap_limit_for", "swap_insert_for", "cycle", "missing", "extra", "wrong_key", "nil", "captured_insert", "captured_limit", "captured_for", "package_insert", "package_limit", "package_for"} {
		t.Run(mode, func(t *testing.T) {
			db := assetReadFixture(t)
			builders := wikiNativeCopyBuilders(db.ClauseBuilders)
			calls := 0
			switch mode {
			case "swap_insert_limit":
				builders["INSERT"], builders["LIMIT"] = builders["LIMIT"], builders["INSERT"]
			case "swap_limit_for":
				builders["LIMIT"], builders["FOR"] = builders["FOR"], builders["LIMIT"]
			case "swap_insert_for":
				builders["INSERT"], builders["FOR"] = builders["FOR"], builders["INSERT"]
			case "cycle":
				builders["INSERT"], builders["LIMIT"], builders["FOR"] = builders["LIMIT"], builders["FOR"], builders["INSERT"]
			case "missing":
				delete(builders, "FOR")
			case "extra":
				builders["WHERE"] = builders["FOR"]
			case "wrong_key":
				builders["SELECT"] = builders["INSERT"]
				delete(builders, "INSERT")
			case "nil":
				builders["LIMIT"] = nil
			case "captured_insert", "captured_limit", "captured_for":
				key := map[string]string{"captured_insert": "INSERT", "captured_limit": "LIMIT", "captured_for": "FOR"}[mode]
				builders[key] = func(clause.Clause, clause.Builder) { calls++ }
			case "package_insert", "package_limit", "package_for":
				key := map[string]string{"package_insert": "INSERT", "package_limit": "LIMIT", "package_for": "FOR"}[mode]
				builders[key] = wikiNativeForeignPackageBuilder
			}
			require.NotPanics(t, func() { require.False(t, wikiNativeSQLiteBuiltinMap(builders)) })
			require.Zero(t, calls, "read metadata only; do not invoke the untrusted function")
			require.True(t, wikiNativeSQLiteBuiltinMap(db.ClauseBuilders), "adversarial map is isolated from the actual DB")
		})
	}
}

func TestWikiNativeBuiltinOriginSeparateConfigMapDoesNotMutateBaseline(t *testing.T) {
	db := assetReadFixture(t)
	original := wikiNativeCopyBuilders(db.ClauseBuilders)
	separate := db.Session(&gorm.Session{NewDB: true, Initialized: true})
	separate.Config.ClauseBuilders = wikiNativeCopyBuilders(db.ClauseBuilders)
	require.True(t, wikiNativeSQLiteBuiltinMap(separate.ClauseBuilders))
	separate.Config.ClauseBuilders["LIMIT"] = wikiNativeForeignPackageBuilder
	require.False(t, wikiNativeSQLiteBuiltinMap(separate.ClauseBuilders))
	for name, before := range original {
		require.Equal(t, reflect.ValueOf(before).Pointer(), reflect.ValueOf(db.ClauseBuilders[name]).Pointer(),
			"this compares an unchanged copied function value only, not general closure identity")
	}
	require.True(t, wikiNativeSQLiteBuiltinMap(db.ClauseBuilders))
}

type wikiNativeSameNameForeignDialect struct{ gorm.Dialector }

func TestWikiNativeBuiltinOriginRejectsSameNameForeignDialect(t *testing.T) {
	db := assetReadFixture(t)
	r := wikiNativeReadRecipe{kind: wikiNativeFind, tenant: 1, kb: "kb", limit: 10}
	q, err := r.build(db.Session(&gorm.Session{NewDB: true, Initialized: true}))
	require.NoError(t, err)
	require.NoError(t, q.Statement.Parse(q.Statement.Model))
	q.Statement.Dest = new([]*WikiPage)
	require.NoError(t, r.matches(q.Statement))
	q.Config.Dialector = wikiNativeSameNameForeignDialect{Dialector: q.Dialector}
	require.Equal(t, "sqlite", q.Name(), "name alone is not trusted dependency identity")
	require.ErrorIs(t, r.matches(q.Statement), errWikiNativeReadUnsupported)
}
