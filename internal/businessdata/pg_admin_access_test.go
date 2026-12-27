package businessdata

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
)

func testAccessChange() AccessGrantChange {
	return AccessGrantChange{
		OperationID: uuid.NewString(), Purpose: "raw_table_review", ExpectedVersion: 7,
		Grant: AccessGrantSpec{
			Scope: AccessGrantScope{
				UserID: "user-synthetic-1", SourceID: "source-synthetic-1", TableID: "sample_table",
			}, Actions: AccessGrantActions{Discover: true, Schema: true, Query: true, CountRows: true},
			Fields: []AccessGrantField{{
				FieldID: "id", Discover: true, Schema: true,
				Project: true, Filter: true, Order: true, Aggregate: []string{AggCount},
			}},
		},
	}
}

func TestAdminAccessStrictConfiguration(t *testing.T) {
	valid := testAccessChange()
	raw, err := json.Marshal(valid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeAccessGrantChange(raw); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*AccessGrantChange){
		"negative_version":  func(v *AccessGrantChange) { v.ExpectedVersion = -1 },
		"denied_with_allow": func(v *AccessGrantChange) { v.Grant.Denied = true },
		"unknown_metric":    func(v *AccessGrantChange) { v.Grant.Fields[0].Aggregate = []string{AggSum} },
		"duplicate_field":   func(v *AccessGrantChange) { v.Grant.Fields = append(v.Grant.Fields, v.Grant.Fields[0]) },
		"sql_identifier":    func(v *AccessGrantChange) { v.Grant.Scope.TableID = "id;DROP" },
		"pii_purpose":       func(v *AccessGrantChange) { v.Purpose = "person@example.invalid" },
		"bad_interval": func(v *AccessGrantChange) {
			now := time.Now()
			v.Grant.NotBefore, v.Grant.ExpiresAt = &now, &now
		},
	} {
		t.Run(name, func(t *testing.T) {
			v := testAccessChange()
			mutate(&v)
			if _, err := validateAccessChange(v); CodeOf(err) != CodeInvalidArguments {
				t.Fatalf("code=%v want INVALID_ARGUMENTS", CodeOf(err))
			}
		})
	}
	for _, bad := range []string{
		`null`, `{}`, `{"operation_id":null}`, string(raw[:len(raw)-1]) + `,"sql":"SELECT 1"}`,
		strings.Replace(string(raw), `"purpose":`, `"purpose":"one","purpose":`, 1),
		strings.Replace(string(raw), `"grant":{`, `"grant":{"subject_live_system_admin":true,`, 1),
		strings.Replace(string(raw), `"grant":{`, `"grant":{"row_policy_id":"forged",`, 1),
	} {
		if _, err := DecodeAccessGrantChange([]byte(bad)); CodeOf(err) != CodeInvalidArguments {
			t.Fatalf("bad shape accepted: code=%v", CodeOf(err))
		}
	}
}

func TestAdminAccessRejectsEveryAPIKeyAndUsesLiveRole(t *testing.T) {
	for _, kind := range []string{"api_key", "personal_key", "identity_only", "", "JWT"} {
		err := accessAdmin(context.Background(), nil, AccessAdminPrincipal{UserID: "owner", Kind: kind})
		if CodeOf(err) != CodePermissionDenied {
			t.Fatalf("kind=%q code=%v", kind, CodeOf(err))
		}
	}
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	mock.ExpectBegin()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for _, admin := range []bool{true, false} {
		mock.ExpectQuery("SELECT is_active, is_system_admin, deleted_at FROM users").WithArgs("owner").
			WillReturnRows(sqlmock.NewRows([]string{"active", "admin", "deleted"}).AddRow(true, admin, nil))
		err := accessAdmin(context.Background(), tx, AccessAdminPrincipal{UserID: "owner", Kind: "jwt"})
		if admin && err != nil || !admin && CodeOf(err) != CodePermissionDenied {
			t.Fatalf("live admin=%v err=%v", admin, err)
		}
	}
	mock.ExpectRollback()
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAdminAccessUnknownFieldRefusesWithoutSilentPartialWrite(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	mock.ExpectBegin()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectExec("INSERT INTO business_data_grants").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("DELETE FROM business_data_field_grants").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO business_data_field_grants").WillReturnResult(sqlmock.NewResult(0, 0))
	err = writeAccessGrant(context.Background(), tx, "actor", uuid.NewString(),
		AccessGrantSnapshot{AccessGrantSpec: testAccessChange().Grant})
	if CodeOf(err) != CodePermissionDenied {
		t.Fatalf("unknown field silently committed: %v", err)
	}
	mock.ExpectRollback()
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPGAdminAccessConcurrentCASHasOneWinner(t *testing.T) {
	f := newPGFixture(t)
	manager := NewPGAdminAccess(f.pools)
	actor := AccessAdminPrincipal{UserID: f.userID, Kind: "jwt"}
	done := make(chan error, 2)
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		change := testAccessChange()
		go func() { <-start; _, err := manager.Put(context.Background(), actor, change); done <- err }()
	}
	close(start)
	winners, conflicts := 0, 0
	for i := 0; i < 2; i++ {
		err := <-done
		var conflict *AccessGrantConflict
		if err == nil {
			winners++
		} else if errors.As(err, &conflict) {
			conflicts++
		} else {
			t.Fatalf("CAS unexpected error %v", err)
		}
	}
	if winners != 1 || conflicts != 1 {
		t.Fatalf("CAS winners=%d conflicts=%d", winners, conflicts)
	}
	var audits int
	row := f.admin.QueryRow(`SELECT count(*) FROM business_data_admin_audits WHERE action='grant.replace'`)
	err := row.Scan(&audits)
	if err != nil || audits != 1 {
		t.Fatalf("CAS audit count=%d err=%v", audits, err)
	}
}

func TestPGAdminAccessCASReplayDenyAndOrdinarySubject(t *testing.T) {
	f := newPGFixture(t)
	manager := NewPGAdminAccess(f.pools)
	actor := AccessAdminPrincipal{UserID: f.userID, Kind: "jwt"}
	change := testAccessChange()
	first, err := manager.Put(context.Background(), actor, change)
	if err != nil || first.Version != 8 || len(first.Fields) != 1 {
		t.Fatalf("put=%+v err=%v", first, err)
	}
	replayed, err := manager.Put(context.Background(), actor, change)
	if err != nil || replayed.Version != first.Version {
		t.Fatalf("replay=%+v err=%v", replayed, err)
	}
	changed := change
	changed.Purpose = "another_purpose"
	_, err = manager.Put(context.Background(), actor, changed)
	var conflict *AccessGrantConflict
	if !errors.As(err, &conflict) {
		t.Fatalf("UUID payload substitution not refused: %v", err)
	}
	changed = testAccessChange()
	_, err = manager.Put(context.Background(), actor, changed)
	if !errors.As(err, &conflict) || conflict.CurrentVersion != 8 {
		t.Fatalf("stale CAS=%v", err)
	}
	changed.ExpectedVersion = 8
	changed.Grant.Denied = true
	changed.Grant.Actions = AccessGrantActions{}
	changed.Grant.Fields = nil
	denied, err := manager.Put(context.Background(), actor, changed)
	if err != nil || !denied.Denied || denied.Version != 9 {
		t.Fatalf("deny=%+v err=%v", denied, err)
	}
	loader := &PGPersonalAuthority{Configs: NewPGSourceConfigs(f.control)}
	_, grant, err := loader.LoadAuthority(context.Background(), AuthorityRequest{
		UserID: f.userID, SourceID: f.sourceID, EntryPoint: EntryPointExternal,
	})
	if err != nil || len(grant.Tables) != 0 {
		t.Fatalf("denied tuple still grants: %v err=%v", grant, err)
	}
	// A future ordinary-user entry can be configured without becoming usable.
	if _, err := f.admin.Exec(`INSERT INTO users(id,username,email,is_active,is_system_admin)
VALUES ('ordinary-config','ordinary','ordinary@example.invalid',true,false)`); err != nil {
		t.Fatal(err)
	}
	ordinary := testAccessChange()
	ordinary.ExpectedVersion, ordinary.Grant.Scope.UserID = 0, "ordinary-config"
	snapshot, err := manager.Put(context.Background(), actor, ordinary)
	if err != nil || snapshot.SubjectLiveSystemAdmin {
		t.Fatalf("ordinary configuration=%+v err=%v", snapshot, err)
	}
	_, _, err = loader.LoadAuthority(context.Background(), AuthorityRequest{
		UserID: "ordinary-config", SourceID: f.sourceID, EntryPoint: EntryPointExternal,
	})
	if CodeOf(err) != CodePermissionDenied {
		t.Fatalf("ordinary configured allow bypassed phase1: %v", err)
	}
}

func TestPGAdminAccessAuditFailureAndDemotion(t *testing.T) {
	f := newPGFixture(t)
	manager := NewPGAdminAccess(f.pools)
	actor := AccessAdminPrincipal{UserID: f.userID, Kind: "jwt"}
	if _, err := f.admin.Exec(`CREATE FUNCTION fail_access_audit() RETURNS trigger LANGUAGE plpgsql AS
$$ BEGIN RAISE EXCEPTION 'synthetic audit fault'; END $$;
CREATE TRIGGER fail_access_audit BEFORE INSERT ON business_data_admin_audits
FOR EACH ROW EXECUTE FUNCTION fail_access_audit()`); err != nil {
		t.Fatal(err)
	}
	_, err := manager.Put(context.Background(), actor, testAccessChange())
	if CodeOf(err) != CodeAuditUnavailable {
		t.Fatalf("audit fault code=%v", CodeOf(err))
	}
	current, err := manager.Get(context.Background(), actor, testAccessChange().Grant.Scope)
	if err != nil || current.Version != 7 {
		t.Fatalf("audit failure did not rollback grant: %+v %v", current, err)
	}
	if _, err := f.admin.Exec(`UPDATE users SET is_system_admin=false WHERE id=$1`, f.userID); err != nil {
		t.Fatal(err)
	}
	_, err = manager.Get(context.Background(), actor, testAccessChange().Grant.Scope)
	if CodeOf(err) != CodePermissionDenied {
		t.Fatalf("demoted JWT read allowed: %v", err)
	}
	_, err = manager.Put(context.Background(), actor, testAccessChange())
	if CodeOf(err) != CodePermissionDenied {
		t.Fatalf("demoted JWT write allowed: %v", err)
	}
}

func TestPGAdminAccessRevokeInflightAndRejectUnknownField(t *testing.T) {
	f, executor, sessions, _ := newPGExecutorFixture(t)
	manager := NewPGAdminAccess(f.pools)
	actor := AccessAdminPrincipal{UserID: f.userID, Kind: "jwt"}
	bad := testAccessChange()
	bad.Grant.Fields[0].FieldID = "missing"
	if _, err := manager.Put(context.Background(), actor, bad); CodeOf(err) != CodePermissionDenied {
		t.Fatalf("missing field silently ignored: %v", err)
	}
	current, err := manager.Get(context.Background(), actor, bad.Grant.Scope)
	if err != nil || current.Version != 7 {
		t.Fatal("invalid field partially committed grant")
	}
	sessions.session.onQuery = func() {
		change := testAccessChange()
		change.Grant.Denied, change.Grant.Actions, change.Grant.Fields = true, AccessGrantActions{}, nil
		if _, err := manager.Put(context.Background(), actor, change); err != nil {
			t.Fatal(err)
		}
	}
	res, err := phase1Service(t, f, executor).Call(context.Background(), assemblyQueryInput(ToolQueryBusinessData))
	if res != nil || CodeOf(err) != CodeRevokedBeforeReturn {
		t.Fatalf("access revoke did not fence in-flight bytes: %v %v", res, err)
	}
}
