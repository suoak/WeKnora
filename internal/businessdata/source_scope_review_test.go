package businessdata

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestTrustedSourceScopeGoTemporaryDirectory(t *testing.T) {
	dir := t.TempDir()
	t.Logf("actual temporary directory: %s", dir)
	if os.Getenv("GOTMPDIR") != "" && strings.HasPrefix(strings.ToUpper(os.Getenv("GOTMPDIR")), "E:") && !strings.HasPrefix(strings.ToUpper(dir), "E:") {
		t.Fatal("child temporary directory escaped E drive")
	}
}

func TestTrustedSourceScopeDirectResolverUnbound(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pools := &PGPools{business: db, maintenance: db, bizSlots: make(chan struct{}, 4), now: time.Now, sourceBoundary: &sourceBoundary{}}
	control, err := NewPGBeginAdmission(pools, "synthetic", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	resolver, err := NewAESGCMCredentialResolver(NewPGSourceConfigs(control), testCredentialKey())
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectBegin()
	mock.ExpectExec("SET LOCAL lock_timeout").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("SET LOCAL statement_timeout").WillReturnResult(sqlmock.NewResult(0, 0))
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
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pools := &PGPools{business: db, maintenance: db, bizSlots: make(chan struct{}, 4), now: time.Now, sourceBoundary: &sourceBoundary{}}
	_, row, _ := syntheticSourceScope(t)
	reviewTx(mock)
	reviewSource(mock, row)
	mock.ExpectRollback()
	executor := &PGExecutor{Control: &PGBeginAdmission{pools: pools, now: time.Now}}
	if executor.serverUUIDFor(context.Background(), "source-synthetic-1") != "" {
		t.Fatal("unbound mutable server UUID treated as approved")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
