package businessdata

import (
	"context"
	"testing"
)

// TestLitePathHasNoPGAdapters verifies the Lite/SQLite path never installs
// PG control-plane adapters, never runs business SQL, and returns a fixed
// unsupported/fail-closed code for non-PG configuration. Ordinary Key and
// knowledge flows are unaffected because nothing here mutates shared tables.
func TestLitePathHasNoPGAdapters(t *testing.T) {
	// A SQLite DSN must be refused by OpenPGPools before any connection or
	// adapter construction.
	pools, err := OpenPGPools(context.Background(), "sqlite3:///tmp/synthetic-lite.db", nil)
	if err == nil || pools != nil || CodeOf(err) != CodeBusinessDataUnsupported {
		t.Fatalf("Lite DSN must be refused with BUSINESS_DATA_UNSUPPORTED, got pools=%v err=%v", pools, err)
	}
	// With nil pools (no PG adapters installed), constructing the control
	// plane must fail closed with a fixed code and not panic.
	control, cerr := NewPGBeginAdmission(nil, "instance-lite", nil, nil)
	if cerr == nil || control != nil || CodeOf(cerr) != CodeCoordinatorUnavailable {
		t.Fatalf("nil pools must fail closed, got control=%v err=%v", control, cerr)
	}
	// PGExecutor with no control must fail closed with no SQL.
	exec := &PGExecutor{}
	if _, err := exec.Execute(context.Background(), PGExecuteRequest{}); err == nil ||
		CodeOf(err) != CodeCoordinatorUnavailable {
		t.Fatalf("PGExecutor without adapters must fail closed, got %v", err)
	}
}
