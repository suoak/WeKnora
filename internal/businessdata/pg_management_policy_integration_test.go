//go:build item7_policy_lock_integration

package businessdata

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/testutil/pgfixtureguard"
	"github.com/google/uuid"
)

// This calls both real services. The reviewed policy service is not yet an
// ancestor of this slice: run only with that fixed dependency integrated, or
// the documented local Go overlay. Default absence is not a passing test.
func TestPGAdminAccessPolicyPutCrossAdminLockOrdering(t *testing.T) {
	f := managementLockFixture(t)
	const target = "policy-admin-target"
	if _, err := f.admin.Exec(`INSERT INTO users(id,username,email,is_active,is_system_admin)
VALUES ($1,'synthetic-policy','synthetic-policy@example.invalid',true,true)`, target); err != nil {
		t.Fatal(err)
	}
	namedPool := func(name string) *PGPools {
		t.Helper()
		u, err := url.Parse(f.dsn)
		if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
			t.Fatal("controlled PostgreSQL URL required")
		}
		q := u.Query()
		q.Set("application_name", name)
		u.RawQuery = q.Encode()
		p, err := OpenPGPools(context.Background(), u.String(), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = p.Close() })
		return p
	}
	access := NewPGAdminAccess(namedPool("phase1-access-cycle"))
	policy := NewPGAdminPolicy(namedPool("phase1-policy-cycle"))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	holder, err := f.admin.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.ExecContext(ctx, "SELECT pg_advisory_xact_lock(734051, 7)"); err != nil {
		t.Fatal(err)
	}
	change := testAccessChange()
	change.ExpectedVersion, change.Grant.Scope.UserID = 0, target
	accessDone := make(chan error, 1)
	go func() {
		_, err := access.Put(ctx, AccessAdminPrincipal{UserID: f.userID, Kind: "jwt"}, change)
		accessDone <- err
	}()
	awaitLock := func(app, event string) {
		t.Helper()
		deadline := time.Now().Add(100 * time.Millisecond)
		for time.Now().Before(deadline) {
			var found bool
			err := f.admin.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
WHERE application_name=$1 AND wait_event_type='Lock' AND ($2='' OR wait_event=$2))`, app, event).Scan(&found)
			if err != nil {
				t.Fatal(err)
			}
			if found {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("controlled management lock interleaving was not reached")
	}
	// Access queues first. Old code has not locked B yet; corrected code has.
	awaitLock("phase1-access-cycle", "advisory")
	policyChange := AdminPolicyChange{OperationID: uuid.NewString(), ExpectedVersion: 1, Policy: DefaultPolicy()}
	policyDone := make(chan error, 1)
	go func() {
		_, err := policy.Put(ctx, target, policyChange)
		policyDone <- err
	}()
	// With old Access order, policy holds B and queues behind Access at L.
	// With corrected order, policy waits for B before ever requesting L.
	awaitLock("phase1-policy-cycle", "")
	if err := holder.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, done := range []chan error{accessDone, policyDone} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("management cross-admin cycle or lost atomic write: %v", err)
			}
		case <-ctx.Done():
			t.Fatal("management transactions did not finish within their existing budgets")
		}
	}
	var audits int
	if err := f.admin.QueryRowContext(ctx, `SELECT count(*) FROM business_data_admin_audits
WHERE operation_id IN ($1,$2) AND outcome='success'`, change.OperationID, policyChange.OperationID).
		Scan(&audits); err != nil || audits != 2 {
		t.Fatalf("management CAS/audit outcomes=%d err=%v", audits, err)
	}
	if _, err := access.Put(ctx, AccessAdminPrincipal{UserID: f.userID, Kind: "jwt"}, change); err != nil {
		t.Fatal(err)
	}
	if _, err := policy.Put(ctx, target, policyChange); err != nil {
		t.Fatal(err)
	}
}

func managementLockFixture(t *testing.T) *pgFixture {
	t.Helper()
	dsn := pgTestDSN(t)
	operator := make(map[string]string)
	for _, name := range pgfixtureguard.OperatorVariables {
		operator[name] = os.Getenv(name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	private, err := pgfixtureguard.OpenPrivate(ctx, dsn, os.Getenv(pgfixtureguard.OptIn), operator)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := private.Close(); err != nil {
			t.Error(err)
		}
	})
	db := private.DB()
	for _, path := range []string{
		filepath.Join("testdata", "pg_business_data_test_schema.sql"),
		filepath.Join("..", "..", "migrations", "versioned", "003076_business_data_cost_metadata.up.sql"),
	} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		ddl := strings.ReplaceAll(string(raw), "CREATE EXTENSION IF NOT EXISTS pgcrypto;", "")
		if _, err := db.ExecContext(ctx, ddl); err != nil {
			t.Fatal(err)
		}
	}
	_, err = db.ExecContext(ctx, `INSERT INTO users(id,username,email,is_active,is_system_admin)
VALUES ('access-admin-actor','synthetic-access','synthetic-access@example.invalid',true,true);
INSERT INTO business_data_sources(source_id,logical_id,enabled,host,port,database_name,
server_uuid,config_version,catalog_version)
VALUES ('source-synthetic-1','source-synthetic-1',false,'127.0.0.1',3306,'synthetic','synthetic-uuid',3,1);
INSERT INTO business_data_tables(source_id,table_id,physical_name,catalog_version,query_enabled,stable_sort_key)
VALUES ('source-synthetic-1','sample_table','sample_table',1,true,'["id"]');
INSERT INTO business_data_fields(source_id,table_id,field_id,ordinal,physical_name,mysql_type,nullable,encoding)
VALUES ('source-synthetic-1','sample_table','id',1,'id','bigint',false,'string');
INSERT INTO business_data_policy(namespace,enabled,version) VALUES ('business_data',false,1);
INSERT INTO business_data_quota_state(namespace,policy_version) VALUES ('business_data',1)`)
	if err != nil {
		t.Fatal(err)
	}
	return &pgFixture{dsn: private.ScopedDSN(), admin: db, userID: "access-admin-actor", sourceID: "source-synthetic-1"}
}
