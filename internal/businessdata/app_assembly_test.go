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
	status       string
	code         string
	ended        sql.NullTime
	sqlTemplate  string
	sqlStarted   sql.NullTime
	callerTenant sql.NullInt64
	entryPoint   string
	toolName     string
}

func assemblyReadAudit(t *testing.T, f *pgFixture, queryID string) assemblyAuditRow {
	t.Helper()
	var row assemblyAuditRow
	if err := f.admin.QueryRow(`
SELECT status, error_code, sql_template, ended_at, sql_started_at,
       caller_tenant_id, entry_point, tool_name
FROM business_data_query_logs WHERE query_id = $1`, queryID).
		Scan(&row.status, &row.code, &row.sqlTemplate, &row.ended, &row.sqlStarted,
			&row.callerTenant, &row.entryPoint, &row.toolName); err != nil {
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

func assemblyLogCount(t *testing.T, f *pgFixture) int {
	t.Helper()
	var count int
	if err := f.admin.QueryRow(`SELECT count(*) FROM business_data_query_logs`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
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

func assemblyService(
	t *testing.T, f *pgFixture, cfg AssemblyConfig, exec *PGExecutor,
) (*Service, *assemblyFakeIdentity) {
	t.Helper()
	provider := &assemblyFakeIdentity{identity: assemblyIdentityFor(t, f)}
	svc := NewService(cfg, ServiceDependencies{
		Control: f.control, Executor: exec, Identity: provider,
	})
	return svc, provider
}

func assemblyQueryInput(tool ToolName) ServiceCallInput {
	return ServiceCallInput{
		OpaqueBearer: "opaque-test-token", EntryPoint: EntryPointExternal,
		ToolName: tool, RequestID: RequestID{Int: 1},
		RawQuery: []byte(`{"schema_version":1,"table_id":"sample_table","select":[{"field":"id"}]}`),
		Catalog:  syntheticCatalog(), Grant: syntheticGrant(),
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
	// Even with an opaque bearer a disabled service rejects without resolving
	// identity or touching PG, so no query_id/audit can be fabricated.
	res, err := svc.Call(context.Background(), ServiceCallInput{
		OpaqueBearer: "opaque-test-token",
		EntryPoint:   EntryPointExternal, ToolName: ToolQueryBusinessData,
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
			"host case and default port",
			[]string{"https://MCP.Example.Invalid:443"},
			[]string{"https://mcp.example.invalid"},
			true,
		},
		{
			"uppercase allowlist normalized",
			[]string{"https://mcp.example.invalid"},
			[]string{"https://MCP.Example.Invalid"},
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

// Strict RFC 6454 origin parsing: no trimming of control/space bytes, no
// backslash, empty host, invalid port, IPv6 default-port normalization and
// config validation using the same parser as request matching.
func TestBusinessDataAssemblyOriginStrictCounterexamples(t *testing.T) {
	allowed := []string{"https://mcp.example.invalid", "https://[::1]"}
	cases := []struct {
		name         string
		raw          string
		wantDecision OriginDecision
		wantAllowed  bool
	}{
		{"backslash host", `https://evil.example\foo`, OriginMalformed, false},
		{"empty host default port", "https://:443", OriginMalformed, false},
		{"alpha port", "https://mcp.example.invalid:abc", OriginMalformed, false},
		{"port overflow", "https://mcp.example.invalid:99999", OriginMalformed, false},
		{"empty port colon", "https://mcp.example.invalid:", OriginMalformed, false},
		{"leading zero port", "https://mcp.example.invalid:0443", OriginMalformed, false},
		{"nul control char", "https://mcp.example.invalid\x00", OriginMalformed, false},
		{"crlf edge trimmed", "\r\nhttps://mcp.example.invalid\r\n", OriginMalformed, false},
		{"comma multi", "https://mcp.example.invalid, https://other.example.invalid", OriginMalformed, false},
		{"uppercase scheme", "HTTPS://mcp.example.invalid", OriginMalformed, false},
		{"ipv6 default port normalized", "https://[::1]:443", OriginSingleValid, true},
		{"ipv6 non-default port", "https://[::1]:8443", OriginSingleValid, false},
		{"ipv6 uppercase hex valid", "https://[::A]:443", OriginSingleValid, false},
		{"host underscore rejected", "https://mcp_example.invalid", OriginMalformed, false},
		{"double colon host", "https://mcp.example.invalid:443:444", OriginMalformed, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			decision, _ := ClassifyOrigin([]string{tc.raw})
			if decision != tc.wantDecision {
				t.Fatalf("ClassifyOrigin(%q)=%s want %s", tc.raw, decision, tc.wantDecision)
			}
			if got := BusinessOriginAllowed([]string{tc.raw}, allowed); got != tc.wantAllowed {
				t.Fatalf("BusinessOriginAllowed(%q)=%v want %v", tc.raw, got, tc.wantAllowed)
			}
		})
	}
	// Configuration allowlist uses the same strict parser.
	for _, bad := range []string{
		"*", "https://mcp.example.invalid/path", "https://:443", `https://evil.example\foo`,
		"https://mcp.example.invalid:abc", "HTTPS://mcp.example.invalid", "ftp://mcp.example.invalid",
		" https://mcp.example.invalid",
	} {
		cfg := DefaultAssemblyConfig()
		cfg.AllowedOrigins = []string{bad}
		if err := ValidateAssemblyConfig(cfg); CodeOf(err) != CodeInvalidArguments {
			t.Fatalf("ValidateAssemblyConfig(%q) err=%v want INVALID_ARGUMENTS", bad, err)
		}
	}
	for _, good := range []string{
		"https://mcp.example.invalid", "http://localhost:8080", "https://[::1]:443",
		"https://MCP.Example.Invalid", "http://127.0.0.1",
	} {
		cfg := DefaultAssemblyConfig()
		cfg.AllowedOrigins = []string{good}
		if err := ValidateAssemblyConfig(cfg); err != nil {
			t.Fatalf("ValidateAssemblyConfig(%q) err=%v want nil", good, err)
		}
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
	zeroHash := PersonalIdentity{KeyID: 1, UserID: "u", ExpiresAt: time.Now().Add(time.Hour)}
	if zeroHash.Valid() {
		t.Fatal("zero hash identity must be invalid")
	}
	zeroExpiry := *got
	zeroExpiry.ExpiresAt = time.Time{}
	if zeroExpiry.Valid() || !zeroExpiry.Expired(time.Now()) {
		t.Fatal("missing expiry must be invalid unless NeverExpires is explicit")
	}
	neverExpires := zeroExpiry
	neverExpires.NeverExpires = true
	if !neverExpires.Valid() || neverExpires.Expired(time.Now()) {
		t.Fatal("explicit never-expiring identity must be valid")
	}
	badTenant := *got
	zero := int64(0)
	badTenant.CallerTenantID = &zero
	if badTenant.Valid() {
		t.Fatal("non-positive caller tenant must be invalid")
	}
}

// With a real synthetic PG control plane, the default-off service sees
// Personal enabled but business not configured: a recognized authenticated
// business call is durably denied before any parameter/origin handling and
// creates no lease/outbox.
func TestPG8ExecutorAssemblyDefaultOffAuditsDeniedAttempt(t *testing.T) {
	f := newPGFixture(t)
	svc, provider := assemblyService(t, f, AssemblyConfig{
		PersonalMCPEnabled: true, IdentityAvailable: true,
	}, nil)
	tenant := int64(9)
	provider.identity.CallerTenantID = &tenant
	if svc.Enabled() || !svc.RoutesActive() || len(svc.Tools()) != 0 {
		t.Fatalf("default-off service state wrong: enabled=%v routes=%v tools=%v",
			svc.Enabled(), svc.RoutesActive(), svc.Tools())
	}
	res, err := svc.Call(context.Background(), assemblyQueryInput(ToolQueryBusinessData))
	if res != nil || err == nil || CodeOf(err) != CodeBusinessDataDisabled {
		t.Fatalf("disabled-family Call result=%v err=%v", res, err)
	}
	if provider.calls != 1 {
		t.Fatalf("provider calls=%d want exactly 1", provider.calls)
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
		if !row.callerTenant.Valid || row.callerTenant.Int64 != tenant {
			t.Fatalf("default-off caller tenant=%v want %d", row.callerTenant, tenant)
		}
		if row.entryPoint != string(EntryPointExternal) || row.toolName != string(ToolQueryBusinessData) {
			t.Fatalf("default-off audit entry=%q tool=%q", row.entryPoint, row.toolName)
		}
		var outboxTenant sql.NullInt64
		if oerr := f.admin.QueryRow(`
SELECT (projection->>'caller_tenant_id')::bigint FROM business_data_usage_outbox
WHERE query_id = $1`, id).Scan(&outboxTenant); oerr != nil {
			t.Fatal(oerr)
		}
		if !outboxTenant.Valid || outboxTenant.Int64 != tenant {
			t.Fatalf("outbox caller tenant=%v want %d", outboxTenant, tenant)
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

// A configured family with a bare/incomplete executor is not advertised as
// enabled; the reviewed executor still fails closed with SOURCE_UNAVAILABLE,
// audits source_error and creates no lease.
func TestPG8ExecutorAssemblyConfiguredWithoutExecutor(t *testing.T) {
	f := newPGFixture(t)
	exec := &PGExecutor{Control: f.control}
	svc, _ := assemblyService(t, f, AssemblyConfig{
		PersonalMCPEnabled: true, IdentityAvailable: true, BusinessFamilyConfigured: true,
	}, exec)
	if svc.Enabled() {
		t.Fatal("bare executor without ports must not report enabled")
	}
	if tools := svc.Tools(); len(tools) != 0 {
		t.Fatalf("bare executor tools=%v want none", tools)
	}
	res, err := svc.Call(context.Background(), assemblyQueryInput(ToolQueryBusinessData))
	if res != nil || err == nil || CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("unwired executor result=%v err=%v", res, err)
	}
	var queryID, status, code string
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

// A nil executor with a configured family still persists an audited
// coordinator-unavailable denial instead of skipping the PG audit seam.
func TestPG8ExecutorAssemblyNilExecutorAuditsDenied(t *testing.T) {
	f := newPGFixture(t)
	svc, _ := assemblyService(t, f, AssemblyConfig{
		PersonalMCPEnabled: true, IdentityAvailable: true, BusinessFamilyConfigured: true,
	}, nil)
	if svc.Enabled() || len(svc.Tools()) != 0 {
		t.Fatal("nil executor service must not be enabled")
	}
	res, err := svc.Call(context.Background(), assemblyQueryInput(ToolQueryBusinessData))
	if res != nil || err == nil || CodeOf(err) != CodeCoordinatorUnavailable {
		t.Fatalf("nil executor result=%v err=%v", res, err)
	}
	var queryID, status, code string
	if qerr := f.admin.QueryRow(
		`SELECT query_id::text, status, error_code FROM business_data_query_logs`).
		Scan(&queryID, &status, &code); qerr != nil {
		t.Fatal(qerr)
	}
	if status != "coordinator_unavailable" || code != string(CodeCoordinatorUnavailable) {
		t.Fatalf("nil executor audit status=%q code=%q", status, code)
	}
	row := assemblyReadAudit(t, f, queryID)
	if !row.ended.Valid || row.sqlTemplate != "" || row.sqlStarted.Valid {
		t.Fatalf("nil executor denial must end before SQL: %+v", row)
	}
	if outbox, leases := assemblyOutboxAndLeaseCounts(t, f, queryID); outbox != 1 || leases != 0 {
		t.Fatalf("nil executor outbox=%d leases=%d want 1/0", outbox, leases)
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
			exec := &PGExecutor{Control: f.control}
			svc, _ := assemblyService(t, f, AssemblyConfig{
				PersonalMCPEnabled: true, IdentityAvailable: true, BusinessFamilyConfigured: true,
				AllowedOrigins: tc.allowed, AllowIsolated: tc.allowIso,
			}, exec)
			in := assemblyQueryInput(ToolQueryBusinessData)
			in.EntryPoint = tc.entry
			in.OriginHeaders = tc.origin
			res, err := svc.Call(context.Background(), in)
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

// The service owns a deep copy of AllowedOrigins: mutating the caller's slice
// after construction cannot change the allowlist.
func TestPG8ExecutorAssemblyAllowedOriginsCopied(t *testing.T) {
	f := newPGFixture(t)
	origins := []string{"https://mcp.example.invalid"}
	exec := &PGExecutor{Control: f.control}
	svc, _ := assemblyService(t, f, AssemblyConfig{
		PersonalMCPEnabled: true, IdentityAvailable: true, BusinessFamilyConfigured: true,
		AllowedOrigins: origins,
	}, exec)
	origins[0] = "https://evil.example.invalid"
	denied := assemblyQueryInput(ToolQueryBusinessData)
	denied.OriginHeaders = []string{"https://evil.example.invalid"}
	res, err := svc.Call(context.Background(), denied)
	if res != nil || err == nil || CodeOf(err) != CodePermissionDenied {
		t.Fatalf("mutated allowlist leaked: result=%v err=%v", res, err)
	}
	allowed := assemblyQueryInput(ToolQueryBusinessData)
	allowed.OriginHeaders = []string{"https://mcp.example.invalid"}
	// The allowed origin passes the local gate and reaches the incomplete
	// executor, which fails closed with SOURCE_UNAVAILABLE.
	if res, err = svc.Call(context.Background(), allowed); res != nil ||
		err == nil || CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("copied allowlist rejected: result=%v err=%v", res, err)
	}
}

// Metadata tools are recognized but have no reviewed PG metadata-lease path;
// the service must audit an unsupported denial rather than guess a path.
func TestPG8ExecutorAssemblyMetaToolsUnsupported(t *testing.T) {
	for _, tool := range []ToolName{ToolListDataTables, ToolGetTableSchema} {
		t.Run(string(tool), func(t *testing.T) {
			f := newPGFixture(t)
			exec := &PGExecutor{Control: f.control}
			svc, _ := assemblyService(t, f, AssemblyConfig{
				PersonalMCPEnabled: true, IdentityAvailable: true, BusinessFamilyConfigured: true,
			}, exec)
			in := assemblyQueryInput(tool)
			in.RequestID = RequestID{Int: 2}
			res, err := svc.Call(context.Background(), in)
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
	exec := &PGExecutor{Control: f.control}
	svc, provider := assemblyService(t, f, AssemblyConfig{
		PersonalMCPEnabled: true, IdentityAvailable: true, BusinessFamilyConfigured: true,
	}, exec)
	if !provider.identity.Valid() || provider.identity.Expired(time.Now()) {
		t.Fatal("identity-only principal must be valid for business")
	}
	wrongOwner := syntheticGrant()
	wrongOwner.UserID = "user-other"
	in := assemblyQueryInput(ToolQueryBusinessData)
	in.Grant = wrongOwner
	res, err := svc.Call(context.Background(), in)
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

// Call only accepts an opaque bearer resolved by the configured provider and
// rechecked against live PG owner/key rows. Invalid, expired, missing or
// forged identity never reaches BeginAttempt/Finalize and never writes an
// audit or outbox row.
func TestPG8ExecutorAssemblyInvalidIdentityNeverPersisted(t *testing.T) {
	f := newPGFixture(t)
	exec := &PGExecutor{Control: f.control}
	cfg := AssemblyConfig{
		PersonalMCPEnabled: true, IdentityAvailable: true, BusinessFamilyConfigured: true,
	}
	t.Run("missing provider", func(t *testing.T) {
		noProvider := NewService(cfg, ServiceDependencies{Control: f.control, Executor: exec})
		res, err := noProvider.Call(context.Background(), assemblyQueryInput(ToolQueryBusinessData))
		if res != nil || err == nil || CodeOf(err) != CodeUnauthenticated {
			t.Fatalf("missing provider result=%v err=%v", res, err)
		}
		if got := assemblyLogCount(t, f); got != 0 {
			t.Fatalf("missing provider persisted %d audit rows", got)
		}
	})
	t.Run("empty bearer", func(t *testing.T) {
		svc, provider := assemblyService(t, f, cfg, exec)
		in := assemblyQueryInput(ToolQueryBusinessData)
		in.OpaqueBearer = ""
		res, err := svc.Call(context.Background(), in)
		if res != nil || err == nil || CodeOf(err) != CodeUnauthenticated {
			t.Fatalf("empty bearer result=%v err=%v", res, err)
		}
		if provider.calls != 0 {
			t.Fatalf("empty bearer called provider %d times", provider.calls)
		}
		if got := assemblyLogCount(t, f); got != 0 {
			t.Fatalf("empty bearer persisted %d audit rows", got)
		}
	})
	t.Run("expired identity", func(t *testing.T) {
		svc, provider := assemblyService(t, f, cfg, exec)
		provider.identity.ExpiresAt = time.Now().Add(-time.Second)
		res, err := svc.Call(context.Background(), assemblyQueryInput(ToolQueryBusinessData))
		if res != nil || err == nil || CodeOf(err) != CodeUnauthenticated {
			t.Fatalf("expired identity result=%v err=%v", res, err)
		}
		if got := assemblyLogCount(t, f); got != 0 {
			t.Fatalf("expired identity persisted %d audit rows", got)
		}
	})
	t.Run("unknown user", func(t *testing.T) {
		svc, provider := assemblyService(t, f, cfg, exec)
		provider.identity.UserID = "user-ghost"
		res, err := svc.Call(context.Background(), assemblyQueryInput(ToolQueryBusinessData))
		if res != nil || err == nil || CodeOf(err) != CodePermissionDenied {
			t.Fatalf("unknown user result=%v err=%v", res, err)
		}
		if got := assemblyLogCount(t, f); got != 0 {
			t.Fatalf("unknown user persisted %d audit rows", got)
		}
	})
	t.Run("wrong key hash", func(t *testing.T) {
		svc, provider := assemblyService(t, f, cfg, exec)
		provider.identity.ExpectedKeyHash[0] ^= 0xff
		res, err := svc.Call(context.Background(), assemblyQueryInput(ToolQueryBusinessData))
		if res != nil || err == nil || CodeOf(err) != CodePermissionDenied {
			t.Fatalf("wrong hash result=%v err=%v", res, err)
		}
		if got := assemblyLogCount(t, f); got != 0 {
			t.Fatalf("wrong hash persisted %d audit rows", got)
		}
	})
	t.Run("inactive owner", func(t *testing.T) {
		if _, err := f.admin.ExecContext(context.Background(),
			`UPDATE users SET is_active=false WHERE id=$1`, f.userID); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = f.admin.ExecContext(context.Background(),
				`UPDATE users SET is_active=true WHERE id=$1`, f.userID)
		})
		svc, _ := assemblyService(t, f, cfg, exec)
		res, err := svc.Call(context.Background(), assemblyQueryInput(ToolQueryBusinessData))
		if res != nil || err == nil || CodeOf(err) != CodePermissionDenied {
			t.Fatalf("inactive owner result=%v err=%v", res, err)
		}
		if got := assemblyLogCount(t, f); got != 0 {
			t.Fatalf("inactive owner persisted %d audit rows", got)
		}
	})
}

// Unknown tool names are argument errors, not authentication failures, for a
// live verified identity; no audit row is fabricated for sealed-unknown tools.
func TestPG8ExecutorAssemblyUnknownToolInvalidArguments(t *testing.T) {
	f := newPGFixture(t)
	exec := &PGExecutor{Control: f.control}
	svc, _ := assemblyService(t, f, AssemblyConfig{
		PersonalMCPEnabled: true, IdentityAvailable: true, BusinessFamilyConfigured: true,
	}, exec)
	res, err := svc.Call(context.Background(), assemblyQueryInput(ToolName("query_business_data_v2")))
	if res != nil || err == nil || CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("unknown tool result=%v err=%v", res, err)
	}
	if got := assemblyLogCount(t, f); got != 0 {
		t.Fatalf("unknown tool persisted %d audit rows", got)
	}
}

// A fully wired PGExecutor (synthetic fake session/observer ports) receives
// the sealed invocation through the service boundary and returns frozen RPC
// bytes only after Finalize commits.
func TestPG8ExecutorAssemblyQueryDelegationSucceeds(t *testing.T) {
	f, exec, sessProv, obs := newPGExecutorFixture(t)
	svc, provider := assemblyService(t, f, AssemblyConfig{
		PersonalMCPEnabled: true, IdentityAvailable: true, BusinessFamilyConfigured: true,
	}, exec)
	if !svc.Enabled() {
		t.Fatal("fully wired business service must be enabled")
	}
	if tools := svc.Tools(); len(tools) != 1 || tools[0] != ToolQueryBusinessData {
		t.Fatalf("business tools=%v want only query_business_data", tools)
	}
	res, err := svc.Call(context.Background(), assemblyQueryInput(ToolQueryBusinessData))
	if err != nil || res == nil || res.Status != "succeeded" || len(res.RPCBytes) == 0 {
		t.Fatalf("delegated query result=%v err=%v", res, err)
	}
	if provider.calls != 1 || sessProv.openCalls != 1 || !sessProv.session.armed {
		t.Fatalf("delegation calls provider=%d opens=%d armed=%v",
			provider.calls, sessProv.openCalls, sessProv.session.armed)
	}
	if obs.calls != 0 {
		t.Fatalf("successful query observed termination %d times", obs.calls)
	}
	var status, outboxStatus string
	if qerr := f.admin.QueryRow(`
SELECT q.status, o.projection->>'status'
FROM business_data_query_logs q JOIN business_data_usage_outbox o USING (query_id)`).
		Scan(&status, &outboxStatus); qerr != nil {
		t.Fatal(qerr)
	}
	if status != "succeeded" || outboxStatus != "succeeded" {
		t.Fatalf("delegated audit status=%q outbox=%q", status, outboxStatus)
	}
}

// The denial candidate uses a stage that codeForStage treats as post-compile,
// so a live key/owner revocation observed inside Finalize reports
// PERMISSION_DENIED instead of being masked by the requested denial code.
func TestPG8ExecutorAssemblyFinalizeLiveRevalidationOverridesStageDenial(t *testing.T) {
	f := newPGFixture(t)
	ctx := context.Background()
	inv := f.sealInvocation(t, "aaaa0000-1111-1111-1111-111111111111", "evt-stage-mask")
	started, err := f.control.BeginAttempt(ctx, inv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.ExecContext(ctx,
		`UPDATE users SET is_active=false WHERE id=$1`, f.userID); err != nil {
		t.Fatal(err)
	}
	res, err := f.control.Finalize(ctx, started, nil, FinalizationCandidate{
		Code: CodeBusinessDataUnsupported, Stage: StageEncoded,
		Disposition: LeaseDispositionTerminal, RequestID: RequestID{Int: 1},
	})
	if err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if res.Status != "denied" || res.Code != CodePermissionDenied || len(res.RPCBytes) != 0 {
		t.Fatalf("finalize masked live denial: status=%q code=%q bytes=%d",
			res.Status, res.Code, len(res.RPCBytes))
	}
	row := assemblyReadAudit(t, f, inv.QueryID())
	if row.status != "denied" || row.code != string(CodePermissionDenied) || !row.ended.Valid {
		t.Fatalf("finalize masked audit row=%+v", row)
	}
}
