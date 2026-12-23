package businessdata

import (
	"context"
	"database/sql"
	"testing"
)

// Embedding only ExecSession deliberately hides the receipt capability.
type pgSessionWithoutReceipt struct{ ExecSession }

func TestPG8ExecutorUnsupportedReceiptRefusesBeforeSQL(t *testing.T) {
	f, exec, provider, observer := newPGExecutorFixture(t)
	provider.override = &pgSessionWithoutReceipt{ExecSession: &provider.session}
	observer.active = true
	req := pgExecRequest(t, f, "eeeeeeee-1111-1111-1111-111111111111", "evt-no-capability")
	res, err := exec.Execute(context.Background(), req)
	if res != nil || CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("unsupported adapter result=%v err=%v", res, err)
	}
	if provider.session.querySQL != "" || provider.session.armed {
		t.Fatal("unsupported adapter dispatched business SELECT")
	}
	var intent, started sql.NullTime
	var terminal sql.NullTime
	var phase string
	if err := f.admin.QueryRow(`SELECT dispatch_intent_at, sql_started_at, terminal_at, phase
FROM business_data_query_leases WHERE query_id=$1`, req.Inv.QueryID()).
		Scan(&intent, &started, &terminal, &phase); err != nil {
		t.Fatal(err)
	}
	if intent.Valid || started.Valid || terminal.Valid || phase != "quarantined" {
		t.Fatalf("unsupported adapter intent=%v started=%v terminal=%v phase=%s", intent, started, terminal, phase)
	}
}

// The BeginAttempt write is forced to fail while parameters are malformed:
// AUDIT_UNAVAILABLE proves Execute reached durable begin before validation.
// With storage restored, the same malformed parameters get a terminal audit.
func TestPG8ExecutorBeginBeforeParameterValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*PGExecuteRequest)
	}{
		{"request id", func(r *PGExecuteRequest) { r.RequestID = RequestID{Int: MaxRPCID + 1} }},
		{"query", func(r *PGExecuteRequest) { r.RawQuery = []byte(`{`) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, exec, provider, _ := newPGExecutorFixture(t)
			req := pgExecRequest(t, f, "eeeeeeee-1111-1111-1111-111111111112", "evt-begin-first")
			tc.mutate(&req)
			f.pools.testBeforeCommit = func() error { return codeError(CodeAuditUnavailable) }
			res, err := exec.Execute(context.Background(), req)
			f.pools.testBeforeCommit = nil
			if res != nil || CodeOf(err) != CodeAuditUnavailable {
				t.Fatalf("begin failure must precede validation: result=%v err=%v", res, err)
			}
			var logs int
			if err := f.admin.QueryRow(`SELECT count(*) FROM business_data_query_logs WHERE query_id=$1`,
				req.Inv.QueryID()).Scan(&logs); err != nil {
				t.Fatal(err)
			}
			if logs != 0 {
				t.Fatal("failed BeginAttempt persisted an audit")
			}
			res, err = exec.Execute(context.Background(), req)
			if res != nil || CodeOf(err) != CodeInvalidArguments || provider.openCalls != 0 {
				t.Fatalf("malformed request result=%v err=%v opens=%d", res, err, provider.openCalls)
			}
			if status := pgAuditStatus(t, f, req.Inv.QueryID()); status != "invalid" {
				t.Fatalf("malformed authenticated attempt status=%s", status)
			}
		})
	}
}

func TestPG8ExecutorObserverIdentityMismatchKeepsQuota(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*ThreadObservation)
	}{
		{"empty UUID", func(o *ThreadObservation) { o.ServerUUID = "" }},
		{"wrong UUID", func(o *ThreadObservation) { o.ServerUUID += "-other" }},
		{"wrong source", func(o *ThreadObservation) { o.SourceID += "-other" }},
		{"wrong generation", func(o *ThreadObservation) { o.SourceGeneration++ }},
		{"wrong thread", func(o *ThreadObservation) { o.ThreadID++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, exec, provider, observer := newPGExecutorFixture(t)
			provider.session.queryErr = &mysqlDriverErrorForTest{}
			observer.mutate = tc.mutate
			req := pgExecRequest(t, f, "eeeeeeee-1111-1111-1111-111111111113", "evt-observer-mismatch")
			res, err := exec.Execute(context.Background(), req)
			if res != nil || CodeOf(err) != CodeSourceUnavailable {
				t.Fatalf("unknown send result=%v err=%v", res, err)
			}
			var phase, evidence string
			var terminal sql.NullTime
			if err := f.admin.QueryRow(`SELECT phase, terminal_at, evidence_id
FROM business_data_query_leases WHERE query_id=$1`, req.Inv.QueryID()).Scan(&phase, &terminal, &evidence); err != nil {
				t.Fatal(err)
			}
			if phase != "quarantined" || terminal.Valid || evidence != "" || observer.calls != 1 {
				t.Fatalf("mismatched observation released quota: phase=%s terminal=%v evidence=%s calls=%d",
					phase, terminal, evidence, observer.calls)
			}
			second := pgExecRequest(t, f, "eeeeeeee-1111-1111-1111-111111111114", "evt-still-quota")
			res, err = exec.Execute(context.Background(), second)
			if res != nil || CodeOf(err) != CodeConcurrencyLimited || provider.openCalls != 1 {
				t.Fatalf("quarantine lost quota: result=%v err=%v opens=%d", res, err, provider.openCalls)
			}
		})
	}
}

func TestPG8ExecutorFinalizeIsolatedPolicyFlip(t *testing.T) {
	f, exec, provider, _ := newPGExecutorFixture(t)
	ctx := context.Background()
	if _, err := f.admin.ExecContext(ctx,
		`UPDATE business_data_policy SET allow_isolated_access=true WHERE namespace='business_data'`); err != nil {
		t.Fatal(err)
	}
	req := pgExecRequest(t, f, "eeeeeeee-1111-1111-1111-111111111115", "evt-isolated-flip")
	req.Inv = f.sealInvocationEntry(t, req.Inv.QueryID(), req.Inv.EventKey(), EntryPointIsolated)
	provider.session.onQuery = func() {
		if _, err := f.admin.ExecContext(ctx,
			`UPDATE business_data_policy SET allow_isolated_access=false WHERE namespace='business_data'`); err != nil {
			t.Fatal(err)
		}
	}
	res, err := exec.Execute(ctx, req)
	if res != nil || CodeOf(err) != CodePermissionDenied {
		t.Fatalf("isolated policy revoked before return: result=%v err=%v", res, err)
	}
	var status, phase, outboxStatus string
	var terminal sql.NullTime
	if err := f.admin.QueryRow(`SELECT q.status, l.phase, l.terminal_at, o.projection->>'status'
FROM business_data_query_logs q JOIN business_data_query_leases l USING(query_id)
JOIN business_data_usage_outbox o USING(query_id) WHERE q.query_id=$1`, req.Inv.QueryID()).
		Scan(&status, &phase, &terminal, &outboxStatus); err != nil {
		t.Fatal(err)
	}
	if status != "denied" || outboxStatus != status || phase != "terminal" || !terminal.Valid {
		t.Fatalf("non-atomic policy denial: audit=%s outbox=%s phase=%s terminal=%v", status, outboxStatus, phase, terminal)
	}
}

func TestPG8ExecutorAuthoritativePolicyVersion(t *testing.T) {
	for _, mismatch := range []bool{false, true} {
		name := "current policy"
		if mismatch {
			name = "stale quota"
		}
		t.Run(name, func(t *testing.T) {
			f, exec, provider, _ := newPGExecutorFixture(t)
			ctx := context.Background()
			if _, err := f.admin.ExecContext(ctx, `UPDATE business_data_policy SET version=7`); err != nil {
				t.Fatal(err)
			}
			if !mismatch {
				if _, err := f.admin.ExecContext(ctx, `UPDATE business_data_quota_state SET policy_version=7`); err != nil {
					t.Fatal(err)
				}
			}
			req := pgExecRequest(t, f, "eeeeeeee-1111-1111-1111-111111111116", "evt-policy-version")
			res, err := exec.Execute(ctx, req)
			if mismatch {
				if res != nil || CodeOf(err) != CodeCoordinatorUnavailable || provider.openCalls != 0 {
					t.Fatalf("stale quota dispatched: result=%v err=%v opens=%d", res, err, provider.openCalls)
				}
				return
			}
			if err != nil || res == nil {
				t.Fatalf("current policy version failed: result=%v err=%v", res, err)
			}
			var version int64
			if err := f.admin.QueryRow(`SELECT policy_version FROM business_data_query_logs WHERE query_id=$1`,
				req.Inv.QueryID()).Scan(&version); err != nil {
				t.Fatal(err)
			}
			if version != 7 {
				t.Fatalf("audit policy version=%d want authoritative 7", version)
			}
		})
	}
}
