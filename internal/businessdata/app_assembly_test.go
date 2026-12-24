package businessdata

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

// Synthetic assembly/provider tests for the default-off application boundary.
// They use the real synthetic PG control plane already exercised by the
// reviewed suite; no real credentials, business MySQL or network source is
// configured by the assembly itself.

// assemblyFakeIdentity is an in-memory structured provider used only by these
// tests. Production wiring must supply an adapter over the existing controlled
// Key/owner services; no real token is accepted or persisted here.
type assemblyFakeIdentity struct {
	identity *PersonalIdentity
	err      error
	calls    int
}

func (f *assemblyFakeIdentity) ResolvePersonalIdentity(
	_ context.Context, opaque string,
) (*PersonalIdentity, error) {
	f.calls++
	if f.err != nil || f.identity == nil || opaque == "" {
		return nil, codeError(CodeUnauthenticated)
	}
	copied := *f.identity
	return &copied, nil
}

type assemblyAuditRow struct {
	status      string
	code        string
	ended       sql.NullTime
	sqlTemplate string
	sqlStarted  sql.NullTime
}

func assemblyReadAudit(t *testing.T, f *pgFixture, queryID string) assemblyAuditRow {
	t.Helper()
	var row assemblyAuditRow
	if err := f.admin.QueryRow(`
SELECT status, error_code, sql_template, ended_at, sql_started_at
FROM business_data_query_logs WHERE query_id = $1`, queryID).
		Scan(&row.status, &row.code, &row.sqlTemplate, &row.ended, &row.sqlStarted); err != nil {
		t.Fatalf("read assembly audit %s: %v", queryID, err)
	}
	return row
}

func assemblyOutboxAndLeaseCounts(t *testing.T, f *pgFixture, queryID string) (outbox, leases int) {
	t.Helper()
	if err := f.admin.QueryRow(
		`SELECT count(*) FROM business_data_usage_outbox WHERE query_id = $1`, queryID).
		Scan(&outbox); err != nil {
		t.Fatal(err)
	}
	if err := f.admin.QueryRow(
		`SELECT count(*) FROM business_data_query_leases WHERE query_id = $1`, queryID).
		Scan(&leases); err != nil {
		t.Fatal(err)
	}
	return outbox, leases
}

func assemblyIdentityFor(t *testing.T, f *pgFixture) *PersonalIdentity {
	t.Helper()
	hash, err := DecodeKeyHashHex(f.keyHash)
	if err != nil {
		t.Fatalf("decode fixture key hash: %v", err)
	}
	return &PersonalIdentity{
		KeyID: f.keyID, UserID: f.userID, ExpectedKeyHash: hash,
		ExpiresAt: time.Now().Add(time.Hour), IdentityOnly: true,
		ScopeType: "user_mcp", Capabilities: []string{}, PersonalScopeMode: "fixed",
	}
}

// The zero assembly is off: no family enabled, routes inactive, no tools, and
// Call fails closed before any database access.
func TestBusinessDataAssemblyDefaultOffFailsClosed(t *testing.T) {
	cfg := DefaultAssemblyConfig()
	if cfg.PersonalMCPEnabled || cfg.BusinessFamilyConfigured || cfg.KnowledgeFamilyConfigured ||
		cfg.IdentityAvailable || cfg.AllowIsolated || len(cfg.AllowedOrigins) != 0 {
		t.Fatalf("default assembly must be completely off: %+v", cfg)
	}
	if PersonalFamilyEnabled(cfg) || RoutesActive(cfg) || BusinessFamilyActive(cfg) {
		t.Fatal("default assembly enabled a family or route")
	}
	svc := NewService(cfg, ServiceDependencies{})
	if svc.Enabled() || svc.RoutesActive() || len(svc.Tools()) != 0 {
		t.Fatal("default service advertised business execution")
	}
	// Even with a valid-looking identity a disabled service rejects without
	// touching PG, so no query_id/audit can be fabricated.
	res, err := svc.Call(context.Background(), ServiceCallInput{
		Identity:   &PersonalIdentity{KeyID: 1, UserID: "u", ExpectedKeyHash: [32]byte{1}},
		EntryPoint: EntryPointExternal, ToolName: ToolQueryBusinessData,
	})
	if res != nil || CodeOf(err) != CodeBusinessDataDisabled {
		t.Fatalf("default-off Call result=%v err=%v", res, err)
	}
}

// Enabled and RoutesActive follow the D0 formulas: business-only becomes
// Enabled without knowledge, but authorization is not claimed and can never
// derive business rights from capabilities or identity_only.
func TestBusinessDataAssemblyEnabledAndRoutesFormulas(t *testing.T) {
	if PersonalFamilyEnabled(AssemblyConfig{PersonalMCPEnabled: true}) {
		t.Fatal("no family configured must stay disabled")
	}
	knowledgeOnly := AssemblyConfig{PersonalMCPEnabled: true, KnowledgeFamilyConfigured: true}
	if !PersonalFamilyEnabled(knowledgeOnly) || RoutesActive(knowledgeOnly) {
		t.Fatalf("knowledge-only formula wrong: enabled=%v routes=%v",
			PersonalFamilyEnabled(knowledgeOnly), RoutesActive(knowledgeOnly))
	}
	if BusinessFamilyActive(knowledgeOnly) {
		t.Fatal("knowledge-only must not activate business")
	}
	businessOnly := AssemblyConfig{PersonalMCPEnabled: true, BusinessFamilyConfigured: true}
	if !PersonalFamilyEnabled(businessOnly) || !BusinessFamilyActive(businessOnly) {
		t.Fatal("business-only must be enabled per D0 without knowledge")
	}
	if RoutesActive(businessOnly) {
		t.Fatal("routes require the identity service flag, not Enabled")
	}
	withIdentity := businessOnly
	withIdentity.IdentityAvailable = true
	if !RoutesActive(withIdentity) {
		t.Fatal("identity-available Personal must mount authentication routes")
	}
	// A disabled Personal switch can never be overridden by a configured family.
	off := withIdentity
	off.PersonalMCPEnabled = false
	if PersonalFamilyEnabled(off) || RoutesActive(off) || BusinessFamilyActive(off) {
		t.Fatal("Personal total switch must override families and identity routes")
	}
}

func TestBusinessDataAssemblyOriginClassification(t *testing.T) {
	cases := []struct {
		name    string
		values  []string
		allowed []string
		wantOK  bool
	}{
		{"native absent", nil, nil, true},
		{"single exact", []string{"https://mcp.example.invalid"}, []string{"https://mcp.example.invalid"}, true},
		{
			"case and default port",
			[]string{"HTTPS://MCP.Example.Invalid:443"},
			[]string{"https://mcp.example.invalid"},
			true,
		},
		{"empty present", []string{""}, []string{"https://mcp.example.invalid"}, false},
		{"null literal", []string{"null"}, []string{"https://mcp.example.invalid"}, false},
		{
			"multiple headers",
			[]string{"https://mcp.example.invalid", "https://mcp.example.invalid"},
			[]string{"https://mcp.example.invalid"},
			false,
		},
		{
			"path rejected",
			[]string{"https://mcp.example.invalid/path"},
			[]string{"https://mcp.example.invalid"},
			false,
		},
		{
			"userinfo rejected",
			[]string{"https://user@mcp.example.invalid"},
			[]string{"https://mcp.example.invalid"},
			false,
		},
		{
			"not allowlisted",
			[]string{"https://other.example.invalid"},
			[]string{"https://mcp.example.invalid"},
			false,
		},
		{"empty allowlist rejects origin", []string{"https://mcp.example.invalid"}, nil, false},
		{"wildcard never matches", []string{"https://mcp.example.invalid"}, []string{"*"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := BusinessOriginAllowed(tc.values, tc.allowed); got != tc.wantOK {
				t.Fatalf("BusinessOriginAllowed(%v, %v)=%v want %v", tc.values, tc.allowed, got, tc.wantOK)
			}
		})
	}
}

func TestBusinessDataAssemblyIdentityShape(t *testing.T) {
	hash, err := DecodeKeyHashHex(syntheticKeyHashHex)
	if err != nil {
		t.Fatal(err)
	}
	provider := &assemblyFakeIdentity{identity: &PersonalIdentity{
		KeyID: 42, UserID: "user-synthetic-1", ExpectedKeyHash: hash,
		ExpiresAt: time.Now().Add(time.Hour), IdentityOnly: true,
		ScopeType: "user_mcp", Capabilities: []string{},
	}}
	got, err := provider.ResolvePersonalIdentity(context.Background(), "opaque-test-token")
	if err != nil || got == nil || got.KeyID != 42 || got.UserID != "user-synthetic-1" {
		t.Fatalf("fake identity resolve result=%v err=%v", got, err)
	}
	// Raw token values must not be accepted as identity material.
	if id, err := provider.ResolvePersonalIdentity(context.Background(), ""); id != nil || err == nil {
		t.Fatal("empty bearer must not resolve to identity")
	}
	expired := *got
	expired.ExpiresAt = time.Now().Add(-time.Second)
	if !expired.Expired(time.Now()) {
		t.Fatal("expired identity must be rejected")
	}
	var zeroHash PersonalIdentity
	if zeroHash.Valid() {
		t.Fatal("zero hash identity must be invalid")
	}
}

// With a real synthetic PG control plane, the default-off service sees
// Personal enabled but business not configured: a recognized authenticated
// business call is durably denied before any parameter/origin handling and
// creates no lease/outbox.
func TestPG8ExecutorAssemblyDefaultOffAuditsDeniedAttempt(t *testing.T) {
	f := newPGFixture(t)
	identityProvider := &assemblyFakeIdentity{identity: assemblyIdentityFor(t, f)}
	identity, err := identityProvider.ResolvePersonalIdentity(context.Background(), "opaque")
	if err != nil || identity == nil {
		t.Fatalf("resolve fixture identity: %v", err)
	}
	svc := NewService(AssemblyConfig{
		PersonalMCPEnabled: true, IdentityAvailable: true,
	}, ServiceDependencies{Control: f.control})
	if svc.Enabled() || !svc.RoutesActive() || len(svc.Tools()) != 0 {
		t.Fatalf("default-off service state wrong: enabled=%v routes=%v tools=%v",
			svc.Enabled(), svc.RoutesActive(), svc.Tools())
	}
	res, err := svc.Call(context.Background(), ServiceCallInput{
		Identity: identity, EntryPoint: EntryPointExternal,
		ToolName: ToolQueryBusinessData, RequestID: RequestID{Int: 1},
		RawQuery: []byte(`{}`), Catalog: syntheticCatalog(), Grant: syntheticGrant(),
	})
	if res != nil || err == nil || CodeOf(err) != CodeBusinessDataDisabled {
		t.Fatalf("disabled-family Call result=%v err=%v", res, err)
	}
	var queryIDs []string
	rows, qerr := f.admin.QueryContext(context.Background(),
		`SELECT query_id::text FROM business_data_query_logs`)
	if qerr != nil {
		t.Fatal(qerr)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		if serr := rows.Scan(&id); serr != nil {
			t.Fatal(serr)
		}
		queryIDs = append(queryIDs, id)
		row := assemblyReadAudit(t, f, id)
		if row.status != "denied" || row.code != string(CodeBusinessDataDisabled) ||
			!row.ended.Valid || row.sqlTemplate != "" || row.sqlStarted.Valid {
			t.Fatalf("default-off denial audit row=%+v", row)
		}
		if outbox, leases := assemblyOutboxAndLeaseCounts(t, f, id); outbox != 1 || leases != 0 {
			t.Fatalf("default-off denial outbox=%d leases=%d want 1/0", outbox, leases)
		}
	}
	if rerr := rows.Err(); rerr != nil {
		t.Fatal(rerr)
	}
	if len(queryIDs) != 1 {
		t.Fatalf("default-off call persisted %d attempts want exactly 1", len(queryIDs))
	}
}

// Configured business without an executor/observer still fails closed with
// SOURCE_UNAVAILABLE, audits source_error and never opens MySQL or creates a
// lease (the same default-off wiring pattern proved by the reviewed combined
// E2E fixture, now via the service boundary).
func TestPG8ExecutorAssemblyConfiguredWithoutExecutor(t *testing.T) {
	f := newPGFixture(t)
	identity := assemblyIdentityFor(t, f)
	exec := &PGExecutor{Control: f.control}
	svc := NewService(AssemblyConfig{
		PersonalMCPEnabled: true, IdentityAvailable: true, BusinessFamilyConfigured: true,
	}, ServiceDependencies{Control: f.control, Executor: exec})
	if !svc.Enabled() {
		t.Fatal("configured business service must report enabled")
	}
	if tools := svc.Tools(); len(tools) != 1 || tools[0] != ToolQueryBusinessData {
		t.Fatalf("business tools=%v want only query_business_data", tools)
	}
	res, err := svc.Call(context.Background(), ServiceCallInput{
		Identity: identity, EntryPoint: EntryPointExternal,
		ToolName: ToolQueryBusinessData, RequestID: RequestID{Int: 1},
		RawQuery: mustJSON(t, sampleQuery(nil)), Catalog: syntheticCatalog(), Grant: syntheticGrant(),
	})
	if res != nil || err == nil || CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("unwired executor result=%v err=%v", res, err)
	}
	var queryID string
	var status, code string
	if err := f.admin.QueryRow(
		`SELECT query_id::text, status, error_code FROM business_data_query_logs`).
		Scan(&queryID, &status, &code); err != nil {
		t.Fatal(err)
	}
	if status != "source_error" || code != string(CodeSourceUnavailable) {
		t.Fatalf("unwired executor audit status=%q code=%q", status, code)
	}
	row := assemblyReadAudit(t, f, queryID)
	if !row.ended.Valid || row.sqlTemplate != "" || row.sqlStarted.Valid {
		t.Fatalf("unwired executor audit must end before SQL: %+v", row)
	}
	if outbox, leases := assemblyOutboxAndLeaseCounts(t, f, queryID); outbox != 1 || leases != 0 {
		t.Fatalf("unwired executor outbox=%d leases=%d want 1/0", outbox, leases)
	}
}

// Origin and isolated gates are applied locally but still produce an audited
// terminal denial; no SQL is sent and no lease is created.
func TestPG8ExecutorAssemblyOriginAndIsolatedDenied(t *testing.T) {
	cases := []struct {
		name     string
		origin   []string
		entry    EntryPoint
		allowIso bool
		allowed  []string
	}{
		{
			"origin not allowlisted",
			[]string{"https://evil.example.invalid"},
			EntryPointExternal, false,
			[]string{"https://mcp.example.invalid"},
		},
		{
			"origin malformed",
			[]string{"https://mcp.example.invalid", "https://second.example.invalid"},
			EntryPointExternal, false,
			[]string{"https://mcp.example.invalid"},
		},
		{"isolated default denied", nil, EntryPointIsolated, false, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPGFixture(t)
			identity := assemblyIdentityFor(t, f)
			exec := &PGExecutor{Control: f.control}
			svc := NewService(AssemblyConfig{
				PersonalMCPEnabled: true, IdentityAvailable: true, BusinessFamilyConfigured: true,
				AllowedOrigins: tc.allowed, AllowIsolated: tc.allowIso,
			}, ServiceDependencies{Control: f.control, Executor: exec})
			res, err := svc.Call(context.Background(), ServiceCallInput{
				Identity: identity, EntryPoint: tc.entry, ToolName: ToolQueryBusinessData,
				RequestID: RequestID{Int: 1}, OriginHeaders: tc.origin,
				RawQuery: mustJSON(t, sampleQuery(nil)), Catalog: syntheticCatalog(), Grant: syntheticGrant(),
			})
			if res != nil || err == nil || CodeOf(err) != CodePermissionDenied {
				t.Fatalf("origin/isolated denial result=%v err=%v", res, err)
			}
			var queryID, status, code string
			if qerr := f.admin.QueryRow(
				`SELECT query_id::text, status, error_code FROM business_data_query_logs`).
				Scan(&queryID, &status, &code); qerr != nil {
				t.Fatal(qerr)
			}
			if status != "denied" || code != string(CodePermissionDenied) {
				t.Fatalf("audit status=%q code=%q", status, code)
			}
			row := assemblyReadAudit(t, f, queryID)
			if !row.ended.Valid || row.sqlTemplate != "" || row.sqlStarted.Valid {
				t.Fatalf("origin/isolated denial must not dispatch SQL: %+v", row)
			}
			if outbox, leases := assemblyOutboxAndLeaseCounts(t, f, queryID); outbox != 1 || leases != 0 {
				t.Fatalf("outbox=%d leases=%d want 1/0", outbox, leases)
			}
		})
	}
}

// Metadata tools are recognized but have no reviewed PG metadata-lease path;
// the service must audit an unsupported denial rather than guess a path.
func TestPG8ExecutorAssemblyMetaToolsUnsupported(t *testing.T) {
	for _, tool := range []ToolName{ToolListDataTables, ToolGetTableSchema} {
		t.Run(string(tool), func(t *testing.T) {
			f := newPGFixture(t)
			identity := assemblyIdentityFor(t, f)
			exec := &PGExecutor{Control: f.control}
			svc := NewService(AssemblyConfig{
				PersonalMCPEnabled: true, IdentityAvailable: true, BusinessFamilyConfigured: true,
			}, ServiceDependencies{Control: f.control, Executor: exec})
			res, err := svc.Call(context.Background(), ServiceCallInput{
				Identity: identity, EntryPoint: EntryPointExternal, ToolName: tool,
				RequestID: RequestID{Int: 2},
			})
			if res != nil || err == nil || CodeOf(err) != CodeBusinessDataUnsupported {
				t.Fatalf("meta tool result=%v err=%v", res, err)
			}
			var queryID, status, code, loggedTool string
			if qerr := f.admin.QueryRow(
				`SELECT query_id::text, status, error_code, tool_name FROM business_data_query_logs`).
				Scan(&queryID, &status, &code, &loggedTool); qerr != nil {
				t.Fatal(qerr)
			}
			if status != "denied" || code != string(CodeBusinessDataUnsupported) || loggedTool != string(tool) {
				t.Fatalf("meta audit status=%q code=%q tool=%q", status, code, loggedTool)
			}
			row := assemblyReadAudit(t, f, queryID)
			if !row.ended.Valid || row.sqlTemplate != "" || row.sqlStarted.Valid {
				t.Fatalf("meta unsupported denial must not dispatch SQL: %+v", row)
			}
			if outbox, leases := assemblyOutboxAndLeaseCounts(t, f, queryID); outbox != 1 || leases != 0 {
				t.Fatalf("outbox=%d leases=%d want 1/0", outbox, leases)
			}
		})
	}
}

// A principal whose identity has no workspace/retrieve capability still may
// use a business grant: the service boundary never derives business access
// from capabilities, scope mode or identity_only, and rejects a grant whose
// user differs from the verified key owner.
func TestPG8ExecutorAssemblyIdentityGrantBoundary(t *testing.T) {
	f := newPGFixture(t)
	identity := assemblyIdentityFor(t, f)
	// Identity with empty capabilities and empty tenant scopes is valid.
	if !identity.Valid() || identity.Expired(time.Now()) {
		t.Fatal("identity-only principal must be valid for business")
	}
	exec := &PGExecutor{Control: f.control}
	svc := NewService(AssemblyConfig{
		PersonalMCPEnabled: true, IdentityAvailable: true, BusinessFamilyConfigured: true,
	}, ServiceDependencies{Control: f.control, Executor: exec})
	wrongOwner := syntheticGrant()
	wrongOwner.UserID = "user-other"
	res, err := svc.Call(context.Background(), ServiceCallInput{
		Identity: identity, EntryPoint: EntryPointExternal, ToolName: ToolQueryBusinessData,
		RequestID: RequestID{Int: 3}, RawQuery: mustJSON(t, sampleQuery(nil)),
		Catalog: syntheticCatalog(), Grant: wrongOwner,
	})
	if res != nil || err == nil || CodeOf(err) != CodePermissionDenied {
		t.Fatalf("mismatched owner result=%v err=%v", res, err)
	}
	var queryID, status, code string
	if qerr := f.admin.QueryRow(
		`SELECT query_id::text, status, error_code FROM business_data_query_logs`).
		Scan(&queryID, &status, &code); qerr != nil {
		t.Fatal(qerr)
	}
	if status != "denied" || code != string(CodePermissionDenied) {
		t.Fatalf("mismatched owner audit status=%q code=%q", status, code)
	}
	row := assemblyReadAudit(t, f, queryID)
	if !row.ended.Valid || row.sqlTemplate != "" || row.sqlStarted.Valid {
		t.Fatalf("mismatched owner denial must not dispatch SQL: %+v", row)
	}
	if outbox, leases := assemblyOutboxAndLeaseCounts(t, f, queryID); outbox != 1 || leases != 0 {
		t.Fatalf("outbox=%d leases=%d want 1/0", outbox, leases)
	}
}
