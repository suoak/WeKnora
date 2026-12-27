package businessdata

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// Capture only synthetic fixture rows before installing an immutable approval.
// Production approval must come from independent reviewed deployment evidence.
func bindSyntheticPGScope(t *testing.T, f *pgFixture) {
	t.Helper()
	if _, err := f.admin.Exec(`UPDATE business_data_sources SET tls_mode='false' WHERE source_id=$1`,
		f.sourceID); err != nil {
		t.Fatal(err)
	}
	configs := NewPGSourceConfigs(f.control)
	row, err := configs.readSource(context.Background(), f.sourceID)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := NewPGSourceCatalog(configs).Load(context.Background(), f.sourceID)
	if err != nil {
		t.Fatal(err)
	}
	var mappings []SourceTableMapping
	for _, table := range catalog.Tables {
		mapping := SourceTableMapping{
			TableID:      table.TableID,
			PhysicalName: table.EffectivePhysical(),
			Fields:       map[string]string{},
		}
		for _, field := range table.Fields {
			mapping.Fields[field.FieldID] = field.EffectivePhysical()
		}
		mappings = append(mappings, mapping)
	}
	scope, err := NewTrustedSourceScope(SourceScopeBinding{
		SourceID: row.SourceID, Host: row.Host, Port: row.Port, Database: row.Database, TLSMode: row.TLSMode,
		ConfigVersion: row.ConfigVersion, CatalogVersion: row.CatalogVersion,
		CredentialKeyID: row.CredentialKeyID, CredentialVersion: row.CredentialVersion, ServerUUID: row.ServerUUID,
	}, strings.Repeat("1", 64), mappings)
	if err != nil {
		t.Fatal(err)
	}
	f.pools.sourceBoundary = &sourceBoundary{scope: scope}
}

func TestPGTrustedSourceScopeAdmissionAndOutputRecheck(t *testing.T) {
	for _, drift := range []struct{ name, sql string }{
		{"endpoint", `UPDATE business_data_sources SET database_name='other_valid_database'`},
		{"credential", `UPDATE business_data_sources SET credential_version=credential_version+1`},
		{"server_uuid", `UPDATE business_data_sources SET server_uuid='other-synthetic-server'`},
		{"table", `UPDATE business_data_tables SET physical_name='other_valid_table'`},
		{"column", `UPDATE business_data_fields SET physical_name='other_valid_column'`},
		{"missing", `UPDATE business_data_tables SET semantics_state='unverified'`},
	} {
		for _, stage := range []string{"load", "admission", "output"} {
			t.Run(drift.name+"/"+stage, func(t *testing.T) {
				f, executor, sessions, _ := newPGExecutorFixture(t)
				bindSyntheticPGScope(t, f)
				svc := phase1Service(t, f, executor)
				mutate := func() {
					if _, err := f.admin.Exec(drift.sql); err != nil {
						t.Fatal(err)
					}
				}
				want := CodeSourceUnavailable
				switch stage {
				case "load":
					mutate()
				case "admission":
					want = CodePermissionDenied
					loader := svc.authority
					svc.authority = personalAuthorityFunc(
						func(ctx context.Context, in AuthorityRequest) (Catalog, VerifiedGrant, error) {
							catalog, grant, err := loader.LoadAuthority(ctx, in)
							if err == nil {
								mutate()
							}
							return catalog, grant, err
						},
					)
				case "output":
					want = CodeRevokedBeforeReturn
					sessions.session.onQuery = mutate
				}
				result, err := svc.Call(context.Background(), assemblyQueryInput(ToolQueryBusinessData))
				if result != nil || CodeOf(err) != want {
					t.Fatalf("result=%v code=%s want=%s", result, CodeOf(err), want)
				}
				if stage != "output" && sessions.session.querySQL != "" {
					t.Fatal("pre-SQL drift reached source query")
				}
				row := assemblyReadAudit(t, f, phase1QueryID(err))
				if !row.ended.Valid || row.code != string(want) {
					t.Fatal("drift denial lost terminal audit")
				}
			})
		}
	}
}

func TestPGTrustedSourceScopeMetadataOutputRecheck(t *testing.T) {
	for _, tool := range []ToolName{ToolListDataTables, ToolGetTableSchema} {
		t.Run(string(tool), func(t *testing.T) {
			f := newPGFixture(t)
			bindSyntheticPGScope(t, f)
			inv := sealMetadataInvocation(t, f, tool, uuid.NewString(), "scope-meta-"+uuid.NewString())
			attempt, err := f.control.BeginAttempt(context.Background(), inv)
			if err != nil {
				t.Fatal(err)
			}
			input := MetadataAdmissionInput{SourceID: f.sourceID}
			if tool == ToolGetTableSchema {
				input.TableID = "sample_table"
			}
			lease, authority, err := f.control.AdmitMetadata(context.Background(), attempt, input)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.admin.Exec(`UPDATE business_data_sources
SET credential_version=credential_version+1`); err != nil {
				t.Fatal(err)
			}
			result, err := f.control.Finalize(context.Background(), attempt, &lease, FinalizationCandidate{
				Stage: StageEncoded, CandidateRPC: []byte(`{"jsonrpc":"2.0","id":1}`),
				Snapshot: authority.Snapshot, TableID: input.TableID, MetadataHash: authority.VisibilityHash,
				Disposition: LeaseDispositionTerminal, RequestID: RequestID{Int: 1},
			})
			if err != nil || result.Code != CodeRevokedBeforeReturn || len(result.RPCBytes) != 0 {
				t.Fatalf("metadata scope drift code=%s bytes=%d err=%v", result.Code, len(result.RPCBytes), err)
			}
		})
	}
}

func TestPGAdminAccessInactiveAllowRefusalAndAuditedRevoke(t *testing.T) {
	f := newPGFixture(t)
	if _, err := f.admin.Exec(`INSERT INTO users(id,username,email,is_active,is_system_admin)
VALUES ('inactive-hardening','synthetic-inactive','inactive@example.invalid',false,false)`); err != nil {
		t.Fatal(err)
	}
	manager := NewPGAdminAccess(f.pools)
	actor := AccessAdminPrincipal{UserID: f.userID, Kind: "jwt"}
	change := testAccessChange()
	change.ExpectedVersion, change.Grant.Scope.UserID = 0, "inactive-hardening"
	if _, err := manager.Put(context.Background(), actor, change); CodeOf(err) != CodePermissionDenied {
		t.Fatalf("inactive allow code=%s", CodeOf(err))
	}
	// An unbound production scope must never prevent a live administrator from
	// revoking an existing or absent tuple with its atomic audit.
	f.pools.sourceBoundary = &sourceBoundary{}
	change.Grant.Denied, change.Grant.Actions, change.Grant.Fields = true, AccessGrantActions{}, nil
	result, err := manager.Put(context.Background(), actor, change)
	if err != nil || result.Version != 1 || !result.Denied {
		t.Fatalf("revoke code=%s", CodeOf(err))
	}
	replay, err := manager.Put(context.Background(), actor, change)
	if err != nil || replay.Version != 1 {
		t.Fatal("historical replay changed or reissued grant")
	}
	history, err := manager.Get(context.Background(), actor, change.Grant.Scope)
	if err != nil || !history.Denied || history.SubjectLiveSystemAdmin {
		t.Fatal("history read widened inactive subject")
	}
	var audits int
	if err := f.admin.QueryRow(`SELECT count(*) FROM business_data_admin_audits WHERE operation_id=$1`,
		change.OperationID).
		Scan(&audits); err != nil || audits != 1 {
		t.Fatal("revoke replay duplicated or omitted audit")
	}
}

func TestPGAdminAccessExplicitProjectAndSubjectMatrix(t *testing.T) {
	for _, op := range []string{AggMin, AggMax, AggCount} {
		for _, project := range []bool{false, true} {
			t.Run(op+map[bool]string{false: "/without_project", true: "/with_project"}[project], func(t *testing.T) {
				f := newPGFixture(t)
				bindSyntheticPGScope(t, f)
				change := testAccessChange()
				change.Grant.Fields[0].Project, change.Grant.Fields[0].Aggregate = project, []string{op}
				_, err := NewPGAdminAccess(
					f.pools,
				).Put(context.Background(), AccessAdminPrincipal{UserID: f.userID, Kind: "jwt"}, change)
				if op != AggCount && !project {
					if CodeOf(err) != CodeInvalidArguments {
						t.Fatalf("code=%s", CodeOf(err))
					}
					var version int64
					if err := f.admin.QueryRow(`SELECT version FROM business_data_grants`).Scan(&version); err != nil ||
						version != 7 {
						t.Fatal("invalid aggregate mutated grant")
					}
				} else if err != nil {
					t.Fatal(err)
				}
			})
		}
	}
	for _, state := range []string{"ordinary", "inactive", "deleted"} {
		t.Run(state, func(t *testing.T) {
			f := newPGFixture(t)
			bindSyntheticPGScope(t, f)
			if _, err := f.admin.Exec(`INSERT INTO users(id,username,email,is_active,is_system_admin)
VALUES ('subject-matrix','subject-matrix','subject-matrix@example.invalid',
	$1,false)`, state != "inactive"); err != nil {
				t.Fatal(err)
			}
			if state == "deleted" {
				if _, err := f.admin.Exec(`UPDATE users SET deleted_at=clock_timestamp()
WHERE id='subject-matrix'`); err != nil {
					t.Fatal(err)
				}
			}
			change := testAccessChange()
			change.ExpectedVersion, change.Grant.Scope.UserID = 0, "subject-matrix"
			manager := NewPGAdminAccess(f.pools)
			actor := AccessAdminPrincipal{UserID: f.userID, Kind: "jwt"}
			result, err := manager.Put(context.Background(), actor, change)
			if state == "ordinary" {
				if err != nil || result.Version != 1 || result.SubjectLiveSystemAdmin {
					t.Fatal("active ordinary future configuration refused or promoted")
				}
				change.ExpectedVersion = 1
			} else if CodeOf(err) != CodePermissionDenied {
				t.Fatalf("inactive/deleted allow code=%s", CodeOf(err))
			}
			f.pools.sourceBoundary = &sourceBoundary{}
			change.OperationID = uuid.NewString()
			change.Grant.Denied, change.Grant.Actions, change.Grant.Fields = true, AccessGrantActions{}, nil
			if _, err := f.admin.Exec(`CREATE FUNCTION fail_scope_revoke_audit() RETURNS trigger LANGUAGE plpgsql AS
$$ BEGIN RAISE EXCEPTION 'synthetic audit failure'; END $$;
CREATE TRIGGER fail_scope_revoke_audit BEFORE INSERT ON business_data_admin_audits
FOR EACH ROW EXECUTE FUNCTION fail_scope_revoke_audit()`); err != nil {
				t.Fatal(err)
			}
			if _, err := manager.Put(context.Background(), actor, change); CodeOf(err) != CodeAuditUnavailable {
				t.Fatalf("audit failure code=%s", CodeOf(err))
			}
			var writes int
			if err := f.admin.QueryRow(`SELECT count(*) FROM business_data_grants WHERE user_id='subject-matrix' AND
revoked_at IS NOT NULL`).Scan(&writes); err != nil ||
				writes != 0 {
				t.Fatal("failed audit committed revocation")
			}
			if _, err := f.admin.Exec(`DROP TRIGGER fail_scope_revoke_audit
ON business_data_admin_audits`); err != nil {
				t.Fatal(err)
			}
			result, err = manager.Put(context.Background(), actor, change)
			if err != nil || !result.Denied || result.Version != change.ExpectedVersion+1 {
				t.Fatal("unbound audited revoke failed")
			}
			if _, err := manager.Put(context.Background(), actor, change); err != nil {
				t.Fatal(err)
			}
			if _, err := manager.Get(context.Background(), actor, change.Grant.Scope); err != nil {
				t.Fatal(err)
			}
			if err := f.admin.QueryRow(`SELECT count(*) FROM business_data_admin_audits WHERE operation_id=$1`,
				change.OperationID).Scan(&writes); err != nil ||
				writes != 1 {
				t.Fatal("revoke replay lost exactly-one audit")
			}
		})
	}
}

func TestPGTrustedSourceScopeUnboundAndPhysicalDrift(t *testing.T) {
	f := newPGFixture(t)
	ctx := context.Background()
	// Explicit synthetic loopback transport before the approval is captured;
	// no production endpoint or TLS configuration is involved.
	_, err := f.admin.Exec(`UPDATE business_data_sources SET tls_mode='false' WHERE source_id=$1`, f.sourceID)
	if err != nil {
		t.Fatal(err)
	}
	configs := NewPGSourceConfigs(f.control)
	loader := NewPGSourceCatalog(configs)
	catalog, err := loader.Load(ctx, f.sourceID)
	if err != nil || len(catalog.Tables) == 0 {
		t.Fatal("synthetic catalog prerequisite failed")
	}
	row, err := configs.readSource(ctx, f.sourceID)
	if err != nil {
		t.Fatal(err)
	}
	var mappings []SourceTableMapping
	for _, table := range catalog.Tables {
		mapping := SourceTableMapping{
			TableID: table.TableID, PhysicalName: table.EffectivePhysical(), Fields: map[string]string{},
		}
		for _, field := range table.Fields {
			mapping.Fields[field.FieldID] = field.EffectivePhysical()
		}
		mappings = append(mappings, mapping)
	}
	scope, err := NewTrustedSourceScope(SourceScopeBinding{
		SourceID: row.SourceID, Host: row.Host, Port: row.Port,
		Database: row.Database, TLSMode: row.TLSMode, ConfigVersion: row.ConfigVersion,
		CatalogVersion: row.CatalogVersion, CredentialKeyID: row.CredentialKeyID,
		CredentialVersion: row.CredentialVersion, ServerUUID: row.ServerUUID,
	}, strings.Repeat("1", 64), mappings)
	if err != nil {
		t.Fatal(err)
	}
	f.pools.sourceBoundary = &sourceBoundary{}
	if _, err := loader.Load(ctx, f.sourceID); CodeOf(err) != CodeSourceUnavailable {
		t.Fatal("unbound source allowed")
	}
	f.pools.sourceBoundary = &sourceBoundary{scope: scope}
	if _, err := loader.Load(ctx, f.sourceID); err != nil {
		t.Fatalf("bound synthetic source: %s", CodeOf(err))
	}
	manager := NewPGAdminAccess(f.pools)
	actor := AccessAdminPrincipal{UserID: f.userID, Kind: "jwt"}
	allowed, err := manager.Put(ctx, actor, testAccessChange())
	if err != nil || allowed.Version != 8 {
		t.Fatalf("bound grant allow code=%s", CodeOf(err))
	}
	if _, err := f.admin.Exec(`UPDATE business_data_tables SET physical_name='outside_valid_table'
WHERE source_id=$1 AND table_id=$2`, f.sourceID, mappings[0].TableID); err != nil {
		t.Fatal(err)
	}
	if _, err := loader.Load(ctx, f.sourceID); CodeOf(err) != CodeSourceUnavailable {
		t.Fatal("physical drift allowed")
	}
	revoke := testAccessChange()
	revoke.ExpectedVersion = allowed.Version
	revoke.Grant.Denied, revoke.Grant.Actions, revoke.Grant.Fields = true, AccessGrantActions{}, nil
	if denied, err := manager.Put(ctx, actor, revoke); err != nil || !denied.Denied || denied.Version != 9 {
		t.Fatal("physical drift prevented audited revocation")
	}
}
