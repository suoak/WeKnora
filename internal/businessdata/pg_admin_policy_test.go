package businessdata

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestAdminPolicyStrictRequest(t *testing.T) {
	change := AdminPolicyChange{OperationID: uuid.NewString(), ExpectedVersion: 1, Policy: DefaultPolicy()}
	raw, err := json.Marshal(change)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeAdminPolicyChange(raw); err != nil {
		t.Fatalf("valid complete replacement refused: %v", err)
	}
	for _, bad := range []string{
		`null`, `{}`, `{"operation_id":"canary","expected_version":0,"policy":{}}`,
		strings.Replace(string(raw), `"enabled":false`, `"enabled":null`, 1),
		strings.Replace(string(raw), `"enabled":false`, `"enabled":false,"enabled":true`, 1),
		strings.Replace(string(raw), `"enabled":false,`, ``, 1),
		strings.Replace(string(raw), `"expected_version":1`, `"expected_version":null`, 1),
		strings.Replace(string(raw), `"expected_version":1`, `"expected_version":1,"actor":"SECRET_CANARY"`, 1),
	} {
		if _, err := DecodeAdminPolicyChange([]byte(bad)); CodeOf(err) != CodeInvalidArguments ||
			strings.Contains(err.Error(), "CANARY") {
			t.Fatalf("malformed management input did not yield a fixed error: %v", err)
		}
	}
}

func TestAdminPolicyChangeBoundsAndUnavailable(t *testing.T) {
	change := AdminPolicyChange{OperationID: uuid.NewString(), Policy: DefaultPolicy()}
	first, err := validateAdminPolicyChange(change)
	if err != nil || len(first) != 64 {
		t.Fatalf("valid policy fingerprint: %v", err)
	}
	second, err := validateAdminPolicyChange(change)
	if err != nil || first != second {
		t.Fatal("same operation payload must have a stable fingerprint")
	}
	change.ExpectedVersion = 1
	second, err = validateAdminPolicyChange(change)
	if err != nil || first == second {
		t.Fatal("expected version is part of the operation binding")
	}
	for name, mutate := range map[string]func(*AdminPolicyChange){
		"nil id":        func(c *AdminPolicyChange) { c.OperationID = uuid.Nil.String() },
		"bad id":        func(c *AdminPolicyChange) { c.OperationID = "not-a-uuid" },
		"negative":      func(c *AdminPolicyChange) { c.ExpectedVersion = -1 },
		"audit off":     func(c *AdminPolicyChange) { c.Policy.AuditRequired = false },
		"excess quota":  func(c *AdminPolicyChange) { c.Policy.GlobalQPS = 4 },
		"null origins":  func(c *AdminPolicyChange) { c.Policy.AllowedOrigins = nil },
		"null wildcard": func(c *AdminPolicyChange) { c.Policy.AllowedOrigins = []string{"*"} },
	} {
		t.Run(name, func(t *testing.T) {
			bad := change
			mutate(&bad)
			if _, err := validateAdminPolicyChange(bad); CodeOf(err) != CodeInvalidArguments {
				t.Fatalf("expected fixed invalid arguments, got %v", err)
			}
		})
	}
	for _, tighten := range []func(*Policy){
		func(p *Policy) { p.MaxIdleConnections = 1 }, func(p *Policy) { p.MaxOpenConnections = 4 },
		func(p *Policy) { p.MaxRows = 30 }, func(p *Policy) { p.MaxResultBytes = 2048 },
		func(p *Policy) { p.QueryTimeoutSeconds = 1 },
	} {
		change.Policy = DefaultPolicy()
		tighten(&change.Policy)
		if _, err := validateAdminPolicyChange(change); CodeOf(err) != CodeBusinessDataUnsupported {
			t.Fatal("unwired runtime limit tightening cannot be silently acknowledged")
		}
	}
	change.Policy = DefaultPolicy()
	var unavailable *PGAdminPolicy
	if _, err := unavailable.Get(context.Background(), "user"); CodeOf(err) != CodeCoordinatorUnavailable {
		t.Fatal("unavailable read did not fail closed")
	}
	if _, err := unavailable.Put(context.Background(), "user", change); CodeOf(err) != CodeCoordinatorUnavailable {
		t.Fatal("unavailable mutation did not fail closed")
	}
}

func TestPGAdminPolicyAtomicCASAndAudit(t *testing.T) {
	f, executor, sessions, _ := newPGExecutorFixture(t)
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.admin.ExecContext(ctx, query, args...); err != nil {
			t.Fatal("isolated admin fixture setup failed")
		}
	}
	// The phase-one fixture already has a default-false role column.
	exec("UPDATE users SET is_system_admin=false WHERE id=$1", f.userID)
	store := NewPGAdminPolicy(f.pools)
	if _, err := store.Get(ctx, f.userID); CodeOf(err) != CodePermissionDenied {
		t.Fatal("ordinary user may not read management policy")
	}
	exec("UPDATE users SET is_system_admin=true WHERE id=$1", f.userID)
	before, err := store.Get(ctx, f.userID)
	if err != nil || before.CurrentVersion != 1 {
		t.Fatalf("read authoritative policy: %v", err)
	}
	change := AdminPolicyChange{OperationID: uuid.NewString(), ExpectedVersion: 1, Policy: before.Policy}
	change.Policy.Enabled = false
	change.Policy.MaxConcurrentQueries = 1
	after, err := store.Put(ctx, f.userID, change)
	if err != nil || after.CurrentVersion != 2 || after.Policy.Enabled {
		t.Fatalf("atomic replacement failed: %v", err)
	}
	request := pgExecRequest(t, f, uuid.NewString(), "evt-admin-policy-disabled")
	_, err = executor.Execute(ctx, request)
	if CodeOf(err) != CodeBusinessDataDisabled || sessions.openCalls != 0 ||
		pgAuditStatus(t, f, request.Inv.QueryID()) != "denied" {
		t.Fatal("committed disable did not refuse new SQL with a terminal audit")
	}
	replay, err := store.Put(ctx, f.userID, change)
	if err != nil || replay.CurrentVersion != after.CurrentVersion {
		t.Fatalf("replay was not idempotent: %v", err)
	}
	stale := change
	stale.OperationID = uuid.NewString()
	_, err = store.Put(ctx, f.userID, stale)
	var conflict *AdminVersionConflict
	if !errors.As(err, &conflict) || conflict.CurrentVersion != 2 {
		t.Fatal("stale version was not refused with current version")
	}
	change.Policy.RetainDays--
	if _, err := store.Put(ctx, f.userID, change); !errors.As(err, &conflict) {
		t.Fatal("operation identifier reuse changed the original payload")
	}
	exec(`CREATE FUNCTION admin_policy_audit_fault() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'synthetic admin audit fault'; END $$;
CREATE TRIGGER admin_policy_audit_fault BEFORE INSERT ON business_data_admin_audits
FOR EACH ROW EXECUTE FUNCTION admin_policy_audit_fault()`)
	change.OperationID, change.ExpectedVersion = uuid.NewString(), 2
	if _, err := store.Put(ctx, f.userID, change); CodeOf(err) != CodeAuditUnavailable {
		t.Fatal("failed durable audit did not refuse management mutation")
	}
	current, err := store.Get(ctx, f.userID)
	if err != nil || current.CurrentVersion != 2 || current.Policy.RetainDays != after.Policy.RetainDays {
		t.Fatal("audit failure did not roll back policy replacement")
	}
	var quotaVersion, auditCount int64
	if err := f.admin.QueryRowContext(ctx, `SELECT policy_version FROM business_data_quota_state
WHERE namespace=$1`, PGNamespaceDefault).Scan(&quotaVersion); err != nil || quotaVersion != 2 {
		t.Fatal("quota generation was not atomic with policy")
	}
	err = f.admin.QueryRowContext(ctx, "SELECT count(*) FROM business_data_admin_audits").Scan(&auditCount)
	if err != nil || auditCount != 1 {
		t.Fatal("replay or refused operation produced duplicate success audit")
	}
}

func TestPGAdminPolicyFirstInstallIsDisabledAndSerialized(t *testing.T) {
	f := newPGFixture(t)
	ctx := context.Background()
	_, err := f.admin.ExecContext(ctx, `DELETE FROM business_data_quota_state; DELETE FROM business_data_policy;
INSERT INTO users(id,username,email,is_system_admin)
VALUES ('second-admin','synthetic','synthetic@example.invalid',true)`)
	if err != nil {
		t.Fatal("isolated installation fixture setup failed")
	}
	store := NewPGAdminPolicy(f.pools)
	snapshot, err := store.Get(ctx, f.userID)
	if err != nil || snapshot.CurrentVersion != 0 || snapshot.Policy.Enabled {
		t.Fatal("missing policy read must return disabled defaults without installation")
	}
	change := AdminPolicyChange{OperationID: uuid.NewString(), Policy: DefaultPolicy()}
	change.Policy.Enabled = true
	if _, err := store.Put(ctx, f.userID, change); CodeOf(err) != CodeInvalidArguments {
		t.Fatal("first installation may not enable queries")
	}
	change.Policy.Enabled = false
	results := make(chan error, 2)
	for _, actor := range []string{f.userID, "second-admin"} {
		go func(actor string) {
			attempt := change
			attempt.OperationID = uuid.NewString()
			_, err := store.Put(ctx, actor, attempt)
			results <- err
		}(actor)
	}
	succeeded := 0
	for range 2 {
		err := <-results
		if err == nil {
			succeeded++
			continue
		}
		var conflict *AdminVersionConflict
		if !errors.As(err, &conflict) && CodeOf(err) != CodeCoordinatorUnavailable {
			t.Fatalf("unexpected concurrent-install refusal: %v", err)
		}
	}
	if succeeded != 1 {
		t.Fatal("only one expected-version-zero installation may commit")
	}
	snapshot, err = store.Get(ctx, f.userID)
	if err != nil || snapshot.CurrentVersion != 1 || snapshot.Policy.Enabled {
		t.Fatal("concurrent installation changed the disabled version-one state")
	}
}
