package businessdata

import (
	"context"
	"encoding/json"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// The actual Put method, not a code-location assertion, must acquire both owner
// rows before the advisory lock. Replaying still returns the audited receipt.
func TestAdminAccessPutLocksOwnersBeforeAdvisory(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	change := testAccessChange()
	change.Grant.Scope.UserID = "target-admin"
	hash, err := validateAccessChange(change)
	if err != nil {
		t.Fatal(err)
	}
	receipt := accessGrantReceipt{Hash: hash, Snapshot: AccessGrantSnapshot{Version: 8, AccessGrantSpec: change.Grant}}
	raw, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectBegin()
	mock.ExpectExec("SET LOCAL lock_timeout").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("SET LOCAL statement_timeout").WillReturnResult(sqlmock.NewResult(0, 0))
	ownerSQL := regexp.QuoteMeta("SELECT is_active, is_system_admin, deleted_at FROM users WHERE id = $1 FOR SHARE")
	for _, id := range []string{"actor-admin", "target-admin"} {
		mock.ExpectQuery(ownerSQL).WithArgs(id).WillReturnRows(sqlmock.NewRows(
			[]string{"active", "admin", "deleted"}).AddRow(true, true, nil))
	}
	mock.ExpectExec(regexp.QuoteMeta("SELECT pg_advisory_xact_lock(734051, 7)")).
		WillReturnResult(sqlmock.NewResult(0, 1))
	target := change.Grant.Scope.SourceID + "/target-admin/" + change.Grant.Scope.TableID
	mock.ExpectQuery("SELECT actor,action,target,redacted_after::text").WithArgs(change.OperationID).
		WillReturnRows(sqlmock.NewRows([]string{"actor", "action", "target", "receipt"}).
			AddRow("actor-admin", "grant.replace", target, string(raw)))
	mock.ExpectCommit()
	pools := &PGPools{business: db, bizSlots: make(chan struct{}, PGBusinessPoolMaxOpen), now: time.Now}
	got, err := NewPGAdminAccess(pools).Put(context.Background(),
		AccessAdminPrincipal{UserID: "actor-admin", Kind: "jwt"}, change)
	if err != nil || got.Version != 8 {
		t.Fatalf("real Put owner/advisory order or replay failed: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
