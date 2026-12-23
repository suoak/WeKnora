package businessdata

import (
	"context"
	"database/sql"
	"testing"
)

// Embedding only ExecSession deliberately hides the receipt capability.
type pgSessionWithoutReceipt struct{ ExecSession }

// ExecutionServerUUID keeps the wrapped session's real execution identity
// visible so this test still reaches the receipt-capability refusal.
func (s *pgSessionWithoutReceipt) ExecutionServerUUID() string {
	if ident, ok := s.ExecSession.(ExecutionServerIdentity); ok {
		return ident.ExecutionServerUUID()
	}
	return ""
}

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
		t.Fatalf("non-atomic policy denial: audit=%s outbox=%s phase=%s terminal=%v",
			status, outboxStatus, phase, terminal)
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
				_, err := f.admin.ExecContext(ctx, `UPDATE business_data_quota_state SET policy_version=7`)
				if err != nil {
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

// Mutate authoritative rows rather than the compiled request. Both admission
// and Finalize must see the current PG authority, including changes made while
// the business adapter is executing outside a PG transaction.
func TestPG8ExecutorAuthorityGates(t *testing.T) {
	for _, tc := range []struct {
		name string
		sql  string
		post Code
	}{
		{"inactive user", `UPDATE users SET is_active=false`, CodePermissionDenied},
		{"revoked key", `UPDATE tenant_api_keys SET revoked_at=clock_timestamp()`, CodePermissionDenied},
		{"expired key", `UPDATE tenant_api_keys SET expires_at=clock_timestamp()`, CodePermissionDenied},
		{"rotated key hash", `UPDATE tenant_api_keys SET key_hash=repeat('b',64)`, CodePermissionDenied},
		{"disabled source", `UPDATE business_data_sources SET enabled=false`, CodeRevokedBeforeReturn},
		{"source catalog", `UPDATE business_data_sources SET catalog_version=2`, CodeRevokedBeforeReturn},
		{"source generation", `UPDATE business_data_sources SET config_version=4`, CodeRevokedBeforeReturn},
		{"disabled table", `UPDATE business_data_tables SET query_enabled=false`, CodeRevokedBeforeReturn},
		{"revoked grant", `UPDATE business_data_grants SET revoked_at=clock_timestamp()`, CodeRevokedBeforeReturn},
		{"grant version", `UPDATE business_data_grants SET version=8`, CodeRevokedBeforeReturn},
		{"grant query action", `UPDATE business_data_grants SET actions=actions-'query'`, CodeRevokedBeforeReturn},
		{
			"grant discover action", `UPDATE business_data_grants SET actions=actions-'discover'`,
			CodeRevokedBeforeReturn,
		},
		{"grant schema action", `UPDATE business_data_grants SET actions=actions-'schema'`, CodeRevokedBeforeReturn},
		{"expired grant", `UPDATE business_data_grants SET expires_at=clock_timestamp()`, CodeRevokedBeforeReturn},
		{
			"future grant", `UPDATE business_data_grants SET not_before=clock_timestamp()+interval '1 hour'`,
			CodeRevokedBeforeReturn,
		},
		{"field project", `UPDATE business_data_field_grants SET project=false`, CodeRevokedBeforeReturn},
	} {
		for _, afterQuery := range []bool{false, true} {
			stage := "admission"
			if afterQuery {
				stage = "finalize"
			}
			t.Run(tc.name+"/"+stage, func(t *testing.T) {
				f, exec, provider, _ := newPGExecutorFixture(t)
				ctx := context.Background()
				mutate := func() {
					if _, err := f.admin.ExecContext(ctx, tc.sql); err != nil {
						t.Fatal(err)
					}
				}
				wantCode := CodePermissionDenied
				if afterQuery {
					provider.session.onQuery = mutate
					wantCode = tc.post
				} else {
					mutate()
				}
				req := pgExecRequest(t, f, "eeeeeeee-1111-1111-1111-111111111117", "evt-authority-gate")
				res, err := exec.Execute(ctx, req)
				if res != nil || CodeOf(err) != wantCode {
					t.Fatalf("authority change result=%v err=%v want=%s", res, err, wantCode)
				}
				wantOpens := 0
				if afterQuery {
					wantOpens = 1
				}
				if provider.openCalls != wantOpens {
					t.Fatalf("session opens=%d want %d", provider.openCalls, wantOpens)
				}
				var audit, outbox string
				if err := f.admin.QueryRow(`SELECT q.status, o.projection->>'status'
FROM business_data_query_logs q JOIN business_data_usage_outbox o USING(query_id)
WHERE q.query_id=$1`, req.Inv.QueryID()).Scan(&audit, &outbox); err != nil {
					t.Fatal(err)
				}
				if audit != fixedCodeToAuditStatus(wantCode) || audit != outbox {
					t.Fatalf("authority denial not atomic: audit=%s outbox=%s", audit, outbox)
				}
			})
		}
	}
}

// TestPG8ExecutorExecutionServerUUIDMismatchQuarantines is the synthetic
// split-backend counterexample: the opened execution session reports a
// different (or missing) server UUID than the approved PG source catalog.
// Before any business SQL or dispatch intent the executor must quarantine
// the lease and retain PG quota.
func TestPG8ExecutorExecutionServerUUIDMismatchQuarantines(t *testing.T) {
	for _, tc := range []struct {
		name string
		uuid string
	}{
		{"different execution server", "uuid-synthetic-other-server"},
		{"missing execution server uuid", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, exec, provider, observer := newPGExecutorFixture(t)
			provider.session.serverUUID = tc.uuid
			observer.active = true
			req := pgExecRequest(t, f, "eeeeeeee-1111-1111-1111-111111111118", "evt-exec-uuid-mismatch")
			res, err := exec.Execute(context.Background(), req)
			if res != nil || err == nil || CodeOf(err) != CodeSourceUnavailable {
				t.Fatalf("execution server UUID mismatch must fail SOURCE_UNAVAILABLE, got %v/%v", res, err)
			}
			if provider.session.querySQL != "" || provider.session.armed || provider.openCalls != 1 {
				t.Fatalf("mismatch dispatched SQL: query=%q armed=%v opens=%d",
					provider.session.querySQL, provider.session.armed, provider.openCalls)
			}
			var phase, evidence, boundUUID string
			var terminal, intent, started sql.NullTime
			if qerr := f.admin.QueryRow(`SELECT phase, terminal_at, evidence_id,
       dispatch_intent_at, sql_started_at, server_uuid
FROM business_data_query_leases WHERE query_id=$1`, req.Inv.QueryID()).
				Scan(&phase, &terminal, &evidence, &intent, &started, &boundUUID); qerr != nil {
				t.Fatal(qerr)
			}
			if phase != "quarantined" || terminal.Valid || evidence != "" ||
				intent.Valid || started.Valid || boundUUID != "" {
				t.Fatalf("mismatch lease not quarantined: phase=%s terminal=%v evidence=%q "+
					"intent=%v started=%v bound=%q",
					phase, terminal.Valid, evidence, intent.Valid, started.Valid, boundUUID)
			}
			if status := pgAuditStatus(t, f, req.Inv.QueryID()); status != "source_error" {
				t.Fatalf("mismatch audit status=%q want source_error", status)
			}
			second := pgExecRequest(t, f, "eeeeeeee-1111-1111-1111-111111111119", "evt-exec-uuid-mismatch-quota")
			res, err = exec.Execute(context.Background(), second)
			if res != nil || err == nil || CodeOf(err) != CodeConcurrencyLimited || provider.openCalls != 1 {
				t.Fatalf("mismatch must retain quota: result=%v err=%v opens=%d", res, err, provider.openCalls)
			}
		})
	}
}
