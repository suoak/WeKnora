package businessdata

import (
	"context"
	"testing"
	"time"
)

func TestBusinessDataAuthoritativeOriginGate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers []string
		policy  string
		want    Code
	}{
		{"native", nil, `[]`, ""},
		{"allowlisted", []string{"https://EXAMPLE.com:443"}, `["https://example.com"]`, ""},
		{"present_denied", []string{"https://example.com"}, `[]`, CodePermissionDenied},
		{"empty_present", []string{""}, `[]`, CodePermissionDenied},
		{
			"duplicate",
			[]string{"https://example.com", "https://example.com"},
			`["https://example.com"]`, CodePermissionDenied,
		},
		{"invalid_policy", nil, `null`, CodeCoordinatorUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inv := &VerifiedInvocation{entryPoint: EntryPointExternal, originHeaders: tc.headers}
			if got := policyGateCode(inv, true, false, tc.policy); got != tc.want {
				t.Fatalf("gate=%s want %s", got, tc.want)
			}
		})
	}
	now := time.Now()
	origins := []string{"https://denied.example"}
	inv, err := sealVerifiedInvocationAt(PrincipalBinding{
		UserID: "user", KeyID: 1, ExpectedKeyHash: [32]byte{1}, EntryPoint: EntryPointExternal,
		ToolName: ToolListDataTables, QueryID: "11111111-2222-3333-4444-555555555555", EventKey: "event",
		AbsoluteDeadline: now.Add(time.Second), OriginHeaders: origins,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	origins[0] = "https://allowed.example"
	if policyGateCode(inv, true, false, `["https://allowed.example"]`) != CodePermissionDenied {
		t.Fatal("sealed Origin changed with caller memory")
	}
}

type personalAuthorityFunc func(context.Context, AuthorityRequest) (Catalog, VerifiedGrant, error)

func (f personalAuthorityFunc) LoadAuthority(
	ctx context.Context, request AuthorityRequest,
) (Catalog, VerifiedGrant, error) {
	return f(ctx, request)
}

func TestPGMetadataPersonalDiscoveryUsesLiveAuthority(t *testing.T) {
	f := newPGFixture(t)
	seedMetadataFixture(t, f)
	provider := &assemblyFakeIdentity{identity: assemblyIdentityFor(t, f)}
	svc := NewService(AssemblyConfig{PersonalMCPEnabled: true, BusinessFamilyConfigured: true}, ServiceDependencies{
		Control: f.control, Metadata: metadataExecutorFor(t, f), SourceID: f.sourceID, Identity: provider,
		Authority: &PGPersonalAuthority{Configs: NewPGSourceConfigs(f.control)},
	})
	tools, err := svc.VisibleTools(context.Background(), "opaque", EntryPointExternal, nil)
	if err != nil || len(tools) != 2 {
		t.Fatalf("tools=%v err=%v", tools, err)
	}
	if assemblyLogCount(t, f) != 0 {
		t.Fatal("discovery fabricated a query attempt")
	}
	if _, err := f.admin.Exec(`UPDATE business_data_grants SET revoked_at=clock_timestamp() WHERE user_id=$1`,
		f.userID); err != nil {
		t.Fatal(err)
	}
	tools, err = svc.VisibleTools(context.Background(), "opaque", EntryPointExternal, nil)
	if err != nil || len(tools) != 0 {
		t.Fatalf("revoked tools=%v err=%v", tools, err)
	}
	if provider.calls != 2 || assemblyLogCount(t, f) != 0 {
		t.Fatal("discovery cached identity or wrote usage")
	}
}

func TestPGMetadataPersonalAuthorityFailureAuditedBeforeLoad(t *testing.T) {
	f := newPGFixture(t)
	svc, _ := assemblyService(t, f, AssemblyConfig{
		PersonalMCPEnabled: true, BusinessFamilyConfigured: true,
	}, &PGExecutor{Control: f.control})
	svc.sourceID = f.sourceID
	svc.authority = personalAuthorityFunc(func(
		_ context.Context, request AuthorityRequest,
	) (Catalog, VerifiedGrant, error) {
		if assemblyLogCount(t, f) != 1 {
			t.Fatal("authority read before durable BEGIN")
		}
		if request.SourceID != f.sourceID || request.UserID != f.userID {
			t.Fatal("untrusted authority attribution")
		}
		return Catalog{}, VerifiedGrant{}, codeError(CodeSourceUnavailable)
	})
	input := assemblyQueryInput(ToolQueryBusinessData)
	input.Catalog.SourceID = "client-forged-source"
	res, err := svc.Call(context.Background(), input)
	if res != nil || CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("res=%v err=%v", res, err)
	}
	var ended int
	err = f.admin.QueryRow(`SELECT count(*) FROM business_data_query_logs
WHERE ended_at IS NOT NULL AND error_code='SOURCE_UNAVAILABLE' AND sql_started_at IS NULL`).Scan(&ended)
	if err != nil || ended != 1 {
		t.Fatalf("audited failure=%d err=%v", ended, err)
	}
}

func TestPGMetadataPersonalOriginRecheckedAtFinalize(t *testing.T) {
	f := newPGFixture(t)
	seedMetadataFixture(t, f)
	ctx := context.Background()
	_, err := f.admin.Exec(`UPDATE business_data_policy SET allowed_origins='["https://allowed.example"]'::jsonb`)
	if err != nil {
		t.Fatal(err)
	}
	inv := sealMetadataInvocation(t, f, ToolListDataTables,
		"b0000000-0000-0000-0000-000000000099", "evt-origin-revoke")
	inv.originHeaders = []string{"https://allowed.example"}
	attempt, err := f.control.BeginAttempt(ctx, inv)
	if err != nil {
		t.Fatal(err)
	}
	lease, authority, err := f.control.AdmitMetadata(ctx, attempt, MetadataAdmissionInput{SourceID: f.sourceID})
	if err != nil {
		t.Fatal(err)
	}
	// Intentionally keep the version unchanged to prove the final gate reads
	// the actual Origin policy rather than relying only on version checks.
	if _, err := f.admin.Exec(`UPDATE business_data_policy SET allowed_origins='[]'::jsonb`); err != nil {
		t.Fatal(err)
	}
	items := []TableActionPayload{}
	for _, table := range VisibleTables(authority.Catalog, authority.Grant) {
		items = append(items, TableActionPayload{
			TableID: table.TableID, DisplayName: table.DisplayName, Actions: table.Actions,
		})
	}
	encoded, err := NewEncoder(MaxRPCBytes).EncodeMeta(RequestID{Int: 1}, inv.QueryID(), ListTablesPayload{
		QueryID: inv.QueryID(), Status: "succeeded", SchemaVersion: authority.Catalog.Version, Tables: items,
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := f.control.Finalize(ctx, attempt, &lease, FinalizationCandidate{
		Stage: StageEncoded, Disposition: LeaseDispositionTerminal, RequestID: RequestID{Int: 1},
		Snapshot: authority.Snapshot, MetadataHash: authority.VisibilityHash, CandidateRPC: encoded,
		ResultMeta: ResultMeta{ResultBytes: int64(len(encoded))},
	})
	if err != nil || result.Code != CodePermissionDenied || len(result.RPCBytes) != 0 {
		t.Fatalf("finalize code=%s err=%v", result.Code, err)
	}
}

func TestPGMetadataPersonalOriginDeniedAtAdmission(t *testing.T) {
	f := newPGFixture(t)
	seedMetadataFixture(t, f)
	svc := NewService(AssemblyConfig{
		PersonalMCPEnabled: true, BusinessFamilyConfigured: true, AllowedOrigins: []string{"https://allowed.example"},
	}, ServiceDependencies{
		Control: f.control, Metadata: metadataExecutorFor(t, f), SourceID: f.sourceID,
		Identity: &assemblyFakeIdentity{identity: assemblyIdentityFor(t, f)},
	})
	res, err := svc.Call(context.Background(), ServiceCallInput{
		OpaqueBearer: "opaque", EntryPoint: EntryPointExternal, ToolName: ToolListDataTables,
		RequestID: RequestID{Int: 1}, OriginHeaders: []string{"https://allowed.example"},
	})
	if res != nil || CodeOf(err) != CodePermissionDenied {
		t.Fatalf("res=%v err=%v", res, err)
	}
	var denied int
	err = f.admin.QueryRow(`SELECT count(*) FROM business_data_query_logs
WHERE status='denied' AND error_code='PERMISSION_DENIED' AND ended_at IS NOT NULL`).Scan(&denied)
	if err != nil || denied != 1 {
		t.Fatalf("audited origin denial=%d err=%v", denied, err)
	}
}
