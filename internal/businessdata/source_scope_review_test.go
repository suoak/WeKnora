package businessdata

import (
	"context"
	"os"
	"strings"
	"testing"
)

func TestTrustedSourceScopeGoTemporaryDirectory(t *testing.T) {
	dir := t.TempDir()
	t.Logf("actual temporary directory: %s", dir)
	if os.Getenv("GOTMPDIR") != "" && strings.HasPrefix(strings.ToUpper(os.Getenv("GOTMPDIR")), "E:") &&
		!strings.HasPrefix(strings.ToUpper(dir), "E:") {
		t.Fatal("child temporary directory escaped E drive")
	}
}

func TestTrustedSourceScopeDirectResolverUnbound(t *testing.T) {
	pools, mock := reviewPools(t)
	pools.sourceBoundary = &sourceBoundary{}
	control, err := NewPGBeginAdmission(pools, "synthetic", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	resolver, err := NewAESGCMCredentialResolver(NewPGSourceConfigs(control), testCredentialKey())
	if err != nil {
		t.Fatal(err)
	}
	reviewTx(mock)
	mock.ExpectRollback()
	material, err := resolver.ResolveCredential(context.Background(), "source-synthetic-1", "key", 1)
	if CodeOf(err) != CodeSourceUnavailable || material.Username != "" || material.Password != "" {
		t.Fatal("unbound direct resolver returned credential material")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestTrustedSourceScopeServerUUIDUnbound(t *testing.T) {
	pools, mock := reviewPools(t)
	pools.sourceBoundary = &sourceBoundary{}
	_, row, _ := syntheticSourceScope(t)
	reviewTx(mock)
	reviewSource(mock, row)
	mock.ExpectRollback()
	executor := &PGExecutor{Control: &PGBeginAdmission{pools: pools, now: pools.now}}
	if executor.serverUUIDFor(context.Background(), "source-synthetic-1") != "" {
		t.Fatal("unbound mutable server UUID treated as approved")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
