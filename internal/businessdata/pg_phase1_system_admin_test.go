package businessdata

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

func phase1QueryID(err error) string {
	var be *Error
	if errors.As(err, &be) {
		return be.QueryID
	}
	return ""
}

func TestPGPhase1SystemAdminConcurrentDemotionFencesOutput(t *testing.T) {
	f, executor, sessions, _ := newPGExecutorFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	sessions.session.onQuery = func() {
		close(entered)
		<-release
	}
	type reply struct {
		result *ServiceCallResult
		err    error
	}
	done := make(chan reply, 1)
	go func() {
		result, err := phase1Service(t, f, executor).Call(
			context.Background(), assemblyQueryInput(ToolQueryBusinessData))
		done <- reply{result, err}
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("query never reached the synthetic SQL port")
	}
	_, updateErr := f.admin.Exec(`UPDATE users SET is_system_admin=false WHERE id=$1`, f.userID)
	close(release)
	if updateErr != nil {
		t.Fatal(updateErr)
	}
	select {
	case got := <-done:
		if got.result != nil || CodeOf(got.err) != CodeRevokedBeforeReturn {
			t.Fatalf("concurrent demotion leaked output result=%v err=%v", got.result, got.err)
		}
		row := assemblyReadAudit(t, f, phase1QueryID(got.err))
		if row.status != "revoked_before_return" || !row.ended.Valid {
			t.Fatal("missing terminal revocation audit")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("in-flight query did not finalize")
	}
}

func TestPGPhase1SystemAdminOwnerAndOldKeyDenials(t *testing.T) {
	for _, change := range []struct{ name, query string }{
		{"disabled", `UPDATE users SET is_active=false`},
		{"deleted", `UPDATE users SET deleted_at=clock_timestamp()`},
		{"revoked", `UPDATE tenant_api_keys SET revoked_at=clock_timestamp()`},
		{"expired", `UPDATE tenant_api_keys SET expires_at=clock_timestamp()-interval '1 second'`},
		{"rotated", `UPDATE tenant_api_keys SET key_hash=repeat('b',64)`},
	} {
		t.Run(change.name, func(t *testing.T) {
			f, executor, _, _ := newPGExecutorFixture(t)
			svc := phase1Service(t, f, executor)
			if _, err := f.admin.Exec(change.query); err != nil {
				t.Fatal(err)
			}
			tools, err := svc.VisibleTools(context.Background(), "opaque", EntryPointExternal, nil)
			if len(tools) != 0 || CodeOf(err) != CodePermissionDenied {
				t.Fatalf("stale identity discovery=%v err=%v", tools, err)
			}
			res, err := svc.Call(context.Background(), assemblyQueryInput(ToolQueryBusinessData))
			if res != nil || CodeOf(err) != CodePermissionDenied {
				t.Fatalf("stale identity call=%v err=%v", res, err)
			}
		})
	}
}

func TestPGPhase1SystemAdminDoesNotBorrowAnotherUsersGrant(t *testing.T) {
	f, executor, _, _ := newPGExecutorFixture(t)
	if _, err := f.admin.Exec(`INSERT INTO users(id,username,email,is_active,is_system_admin)
VALUES ('other-admin','other','other@example.invalid',true,true);
INSERT INTO tenant_api_keys(id,owner_user_id,scope_type,name,key_hash)
VALUES (43,'other-admin','user_mcp','other',repeat('b',64))`); err != nil {
		t.Fatal(err)
	}
	svc := phase1Service(t, f, executor)
	identity := assemblyIdentityFor(t, f)
	identity.UserID, identity.KeyID = "other-admin", 43
	// Match this distinct synthetic credential so the no-grant assertion reaches
	// authorization rather than failing the credential hash check first.
	for i := range identity.ExpectedKeyHash {
		identity.ExpectedKeyHash[i] = 0xbb
	}
	svc.identity = &assemblyFakeIdentity{identity: identity}
	tools, err := svc.VisibleTools(context.Background(), "opaque", EntryPointExternal, nil)
	if err != nil || len(tools) != 0 {
		t.Fatalf("another admin borrowed grants: %v %v", tools, err)
	}
	res, err := svc.Call(context.Background(), assemblyQueryInput(ToolQueryBusinessData))
	if res != nil || CodeOf(err) != CodePermissionDenied {
		t.Fatalf("cross-user call=%v err=%v", res, err)
	}
	// A provider cannot bind another owner's key to the caller, even if both
	// users are admins and one of them has source grants.
	identity.KeyID = f.keyID
	identity.ExpectedKeyHash = assemblyIdentityFor(t, f).ExpectedKeyHash
	svc.identity = &assemblyFakeIdentity{identity: identity}
	res, err = svc.Call(context.Background(), assemblyQueryInput(ToolQueryBusinessData))
	if res != nil || CodeOf(err) != CodePermissionDenied {
		t.Fatalf("cross-owner key accepted %v %v", res, err)
	}
}

func phase1Service(t *testing.T, f *pgFixture, executor *PGExecutor) *Service {
	t.Helper()
	return NewService(AssemblyConfig{PersonalMCPEnabled: true, BusinessFamilyConfigured: true}, ServiceDependencies{
		Control: f.control, Executor: executor, Metadata: metadataExecutorFor(t, f), SourceID: f.sourceID,
		Identity:  &assemblyFakeIdentity{identity: assemblyIdentityFor(t, f)},
		Authority: &PGPersonalAuthority{Configs: NewPGSourceConfigs(f.control)},
	})
}

func TestPGPhase1SystemAdminDiscoveryAndAuditedDenials(t *testing.T) {
	for _, tool := range BusinessToolNames() {
		t.Run(string(tool), func(t *testing.T) {
			f, executor, sessions, _ := newPGExecutorFixture(t)
			if _, err := f.admin.Exec(`UPDATE users SET is_system_admin=false WHERE id=$1`, f.userID); err != nil {
				t.Fatal(err)
			}
			svc := phase1Service(t, f, executor)
			tools, err := svc.VisibleTools(context.Background(), "opaque", EntryPointExternal, nil)
			if CodeOf(err) != CodePermissionDenied || len(tools) != 0 || assemblyLogCount(t, f) != 0 {
				t.Fatalf("ordinary discovery tools=%v code=%v logs=%d", tools, CodeOf(err), assemblyLogCount(t, f))
			}
			in := assemblyQueryInput(tool)
			if tool == ToolGetTableSchema {
				in.TableID = "sample_table"
			}
			res, err := svc.Call(context.Background(), in)
			if res != nil || CodeOf(err) != CodePermissionDenied {
				t.Fatalf("ordinary call result=%v err=%v", res, err)
			}
			queryID := phase1QueryID(err)
			if !validQueryID(queryID) {
				t.Fatal("authenticated denial lost query id")
			}
			row := assemblyReadAudit(t, f, queryID)
			if row.status != "denied" || row.code != string(CodePermissionDenied) || !row.ended.Valid ||
				row.sqlStarted.Valid || sessions.session.querySQL != "" {
				t.Fatalf("denial not fail-closed: %+v", row)
			}
			outbox, leases := assemblyOutboxAndLeaseCounts(t, f, queryID)
			if outbox != 1 || leases != 0 {
				t.Fatalf("denial outbox=%d leases=%d", outbox, leases)
			}
		})
	}
}

func TestPGPhase1SystemAdminStillRequiresGrant(t *testing.T) {
	for _, tool := range BusinessToolNames() {
		for _, granted := range []bool{false, true} {
			name := string(tool) + "/without_grant"
			if granted {
				name = string(tool) + "/with_grant"
			}
			t.Run(name, func(t *testing.T) {
				f, executor, sessions, _ := newPGExecutorFixture(t)
				if !granted {
					_, err := f.admin.Exec(`UPDATE business_data_grants SET revoked_at=clock_timestamp()`)
					if err != nil {
						t.Fatal(err)
					}
				}
				svc := phase1Service(t, f, executor)
				tools, err := svc.VisibleTools(context.Background(), "opaque", EntryPointExternal, nil)
				if err != nil {
					t.Fatal(err)
				}
				if granted && len(tools) != 3 || !granted && len(tools) != 0 {
					t.Fatalf("grant discovery=%v", tools)
				}
				in := assemblyQueryInput(tool)
				if tool == ToolGetTableSchema {
					in.TableID = "sample_table"
				}
				res, err := svc.Call(context.Background(), in)
				if !granted {
					if CodeOf(err) != CodePermissionDenied || res != nil || sessions.session.querySQL != "" {
						t.Fatalf("admin without grant result=%v err=%v", res, err)
					}
				} else if err != nil || res == nil || res.Status != "succeeded" || len(res.RPCBytes) == 0 {
					t.Fatalf("admin+grant result=%v err=%v", res, err)
				}
			})
		}
	}
}

func TestPGPhase1SystemAdminAdmissionRechecksRole(t *testing.T) {
	f, executor, sessions, _ := newPGExecutorFixture(t)
	svc := phase1Service(t, f, executor)
	loader := svc.authority
	svc.authority = personalAuthorityFunc(func(
		ctx context.Context, in AuthorityRequest,
	) (Catalog, VerifiedGrant, error) {
		catalog, grant, err := loader.LoadAuthority(ctx, in)
		if err != nil {
			return catalog, grant, err
		}
		_, err = f.admin.Exec(`UPDATE users SET is_system_admin=false WHERE id=$1`, f.userID)
		return catalog, grant, err
	})
	res, err := svc.Call(context.Background(), assemblyQueryInput(ToolQueryBusinessData))
	if res != nil || CodeOf(err) != CodePermissionDenied || sessions.session.querySQL != "" {
		t.Fatalf("demotion before SQL result=%v err=%v", res, err)
	}
	row := assemblyReadAudit(t, f, phase1QueryID(err))
	if row.status != "denied" || !row.ended.Valid {
		t.Fatalf("admission denial audit=%+v", row)
	}
}

func TestPGPhase1SystemAdminFinalizerDiscardsAfterDemotion(t *testing.T) {
	f, executor, sessions, _ := newPGExecutorFixture(t)
	svc := phase1Service(t, f, executor)
	sessions.session.onQuery = func() {
		if _, err := f.admin.Exec(`UPDATE users SET is_system_admin=false WHERE id=$1`, f.userID); err != nil {
			t.Fatal(err)
		}
	}
	res, err := svc.Call(context.Background(), assemblyQueryInput(ToolQueryBusinessData))
	if res != nil || CodeOf(err) != CodeRevokedBeforeReturn || sessions.session.querySQL == "" {
		t.Fatalf("inflight demotion result=%v err=%v", res, err)
	}
	row := assemblyReadAudit(t, f, phase1QueryID(err))
	if row.status != "revoked_before_return" || row.code != string(CodeRevokedBeforeReturn) || !row.ended.Valid {
		t.Fatalf("demotion audit=%+v", row)
	}
	tools, err := svc.VisibleTools(context.Background(), "opaque", EntryPointExternal, nil)
	if len(tools) != 0 || CodeOf(err) != CodePermissionDenied {
		t.Fatal("discovery reused stale admin role")
	}
}

func TestPGPhase1SystemAdminMetadataFinalizerRechecks(t *testing.T) {
	for _, tool := range []ToolName{ToolListDataTables, ToolGetTableSchema} {
		t.Run(string(tool), func(t *testing.T) {
			f := newPGFixture(t)
			inv := sealMetadataInvocation(t, f, tool, uuid.NewString(), "role-meta-"+uuid.NewString())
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
			if _, err := f.admin.Exec(`UPDATE users SET is_system_admin=false WHERE id=$1`, f.userID); err != nil {
				t.Fatal(err)
			}
			result, err := f.control.Finalize(context.Background(), attempt, &lease, FinalizationCandidate{
				Stage: StageEncoded, CandidateRPC: []byte(`{"jsonrpc":"2.0","id":1}`),
				Snapshot: authority.Snapshot, TableID: input.TableID, MetadataHash: authority.VisibilityHash,
				Disposition: LeaseDispositionTerminal, RequestID: RequestID{Int: 1},
			})
			if err != nil || result.Code != CodeRevokedBeforeReturn || len(result.RPCBytes) != 0 {
				t.Fatalf("metadata role shrink code=%v bytes=%d err=%v", result.Code, len(result.RPCBytes), err)
			}
		})
	}
}
