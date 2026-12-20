package types

import (
	"reflect"
	"runtime"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm/clause"
)

// PRIVATE pinned-compiler/dependency compatibility check, never read authority
// or general closure identity. SQLite1.6.0's three literals have no captures.
// Root measured distinct inlined PCs at identical declaration file/lines.
// Unknown metadata/toolchain forms fail closed. Privileged server code can
// mutate compiler/config state; this is not a hostile-server sandbox. Config
// maps and callback registries must remain immutable after trusted bootstrap.
func wikiNativeSQLiteBuiltinMap(installed map[string]clause.ClauseBuilder) bool {
	// This reference is freshly constructed by the exact pinned dependency,
	// not captured from caller Config or an observed application map. Never
	// execute an installed function to inspect its behavior.
	trusted := (sqlite.Dialector{}).ClauseBuilders()
	known := [...]struct{ key, declaration, initialized string }{
		{"INSERT", "gorm.io/driver/sqlite.Dialector.ClauseBuilders.func1", "gorm.io/driver/sqlite.Dialector.Initialize.Dialector.ClauseBuilders.func1"},
		{"LIMIT", "gorm.io/driver/sqlite.Dialector.ClauseBuilders.func2", "gorm.io/driver/sqlite.Dialector.Initialize.Dialector.ClauseBuilders.func2"},
		{"FOR", "gorm.io/driver/sqlite.Dialector.ClauseBuilders.func3", "gorm.io/driver/sqlite.Dialector.Initialize.Dialector.ClauseBuilders.func3"},
	}
	if len(installed) != len(known) || len(trusted) != len(known) {
		return false
	}
	for _, fixed := range known {
		actual, reference := installed[fixed.key], trusted[fixed.key]
		if actual == nil || reference == nil {
			return false
		}
		actualPC, referencePC := reflect.ValueOf(actual).Pointer(), reflect.ValueOf(reference).Pointer()
		actualFn, referenceFn := runtime.FuncForPC(actualPC), runtime.FuncForPC(referencePC)
		if actualFn == nil || referenceFn == nil ||
			actualFn.Name() != fixed.declaration && actualFn.Name() != fixed.initialized {
			return false
		}
		actualFile, actualLine := actualFn.FileLine(actualPC)
		referenceFile, referenceLine := referenceFn.FileLine(referencePC)
		// Compare complete compiler-reported paths exactly. No basename,
		// suffix/regex matching, normalization, caller metadata or PC fallback.
		if referenceFile == "" || referenceLine <= 0 || actualFile != referenceFile || actualLine != referenceLine {
			return false
		}
	}
	return true
}
