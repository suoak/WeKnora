package businessdata

import (
	"context"
	"testing"
	"time"
)

func TestPG6CleanupUsesAuthoritativeRetention(t *testing.T) {
	f := newPGFixture(t)
	ctx := context.Background()
	seed := func(id string, age int) {
		t.Helper()
		ended := time.Now().UTC().AddDate(0, 0, -age)
		_, err := f.admin.ExecContext(ctx, `INSERT INTO business_data_query_logs
(query_id,event_key,user_id,api_key_id,entry_point,tool_name,status,phase,started_at,ended_at)
VALUES ($1,$2,$3,$4,'external','query_business_data','succeeded','succeeded',$5,$5)`,
			id, "evt-"+id, f.userID, f.keyID, ended)
		if err != nil {
			t.Fatal(err)
		}
	}
	seed("cccccccc-9999-0000-0000-000000000001", 30)
	seed("cccccccc-9999-0000-0000-000000000002", 120)
	_, err := f.admin.ExecContext(ctx,
		`UPDATE business_data_policy SET retain_days=90,version=9 WHERE namespace='business_data'`)
	if err != nil {
		t.Fatal(err)
	}
	// A stale local caller requesting one day must not delete the 30-day row.
	r, err := f.control.CleanupQueryLogs(ctx, "policy-90-local-1", 1, 500)
	if err != nil || r.Deleted != 1 {
		t.Fatalf("policy90 deleted=%d err=%v", r.Deleted, err)
	}
	_, err = f.admin.ExecContext(ctx,
		`UPDATE business_data_policy SET retain_days=7,version=10 WHERE namespace='business_data'`)
	if err != nil {
		t.Fatal(err)
	}
	r, err = f.control.CleanupQueryLogsWithPolicy(ctx, "policy-7", 500)
	if err != nil || r.Deleted != 1 {
		t.Fatalf("policy7 deleted=%d err=%v", r.Deleted, err)
	}
	var version int64
	err = f.admin.QueryRowContext(ctx,
		`SELECT policy_version FROM business_data_cleanup_runs WHERE operation_id='policy-7'`).Scan(&version)
	if err != nil || version != 10 {
		t.Fatalf("policy version=%d err=%v", version, err)
	}
	seed("cccccccc-9999-0000-0000-000000000003", 120)
	// This disposable fixture owns its quota namespace. Respect its RESTRICT
	// foreign key when constructing the missing-policy fault; production
	// constraints remain intact.
	_, err = f.admin.ExecContext(ctx, `DELETE FROM business_data_quota_state WHERE namespace='business_data'`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.admin.ExecContext(ctx, `DELETE FROM business_data_policy WHERE namespace='business_data'`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.control.CleanupQueryLogsWithPolicy(ctx, "missing-policy", 500); err == nil {
		t.Fatal("missing authoritative policy accepted")
	}
	var remaining int
	err = f.admin.QueryRowContext(ctx, `SELECT count(*) FROM business_data_query_logs`).Scan(&remaining)
	if err != nil || remaining != 1 {
		t.Fatalf("missing policy lost logs count=%d err=%v", remaining, err)
	}
}
