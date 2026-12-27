package businessdata

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestPGTrustedSourceScopeApprovedFileRuntimeAndRevocation(t *testing.T) {
	f := newPGFixture(t)
	bindSyntheticPGScope(t, f)
	binding := f.pools.sourceBoundary.scope.binding
	document := trustedSourceScopeDocument{
		Version:        1,
		Binding:        binding,
		EvidenceSHA256: strings.Repeat("1", 64),
		Tables: []SourceTableMapping{
			{TableID: "sample_table", PhysicalName: "sample_table", Fields: map[string]string{"id": "id"}},
		},
	}
	for i := 0; i < 8; i++ {
		name := fmt.Sprintf("synthetic_aux_%d", i)
		if _, err := f.admin.Exec(`INSERT INTO
business_data_tables(source_id,table_id,physical_name,catalog_version,query_enabled,stable_sort_key)
VALUES($1,$2,$2,1,true,'["id"]')`,
			f.sourceID, name); err != nil {
			t.Fatal(err)
		}
		if _, err := f.admin.Exec(`INSERT INTO
business_data_fields(source_id,table_id,field_id,ordinal,physical_name,mysql_type,nullable,encoding)
VALUES($1,$2,'id',1,'id','bigint',false,'string')`,
			f.sourceID, name); err != nil {
			t.Fatal(err)
		}
		document.Tables = append(
			document.Tables,
			SourceTableMapping{TableID: name, PhysicalName: name, Fields: map[string]string{"id": "id"}},
		)
	}
	sealer, err := NewAESGCMCredentialResolver(NewPGSourceConfigs(f.control), testCredentialKey())
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := sealer.SealCredential(
		f.sourceID,
		binding.CredentialKeyID,
		binding.CredentialVersion,
		"synthetic-user",
		"synthetic-password",
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.Exec(`UPDATE business_data_sources SET credential_ciphertext=$2 WHERE source_id=$1`,
		f.sourceID, encrypted); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	path, digest := reviewScopeFile(t, raw)
	t.Run("enabled_without_approval", func(t *testing.T) {
		unbound, err := BuildRuntimeAssembly(context.Background(), RuntimeAssemblyConfig{
			Assembly: AssemblyConfig{
				PersonalMCPEnabled: true, BusinessFamilyConfigured: true, IdentityAvailable: true,
			},
			PGDSN: f.dsn, InstanceID: "synthetic-unbound-runtime", SourceID: f.sourceID,
			SystemKey: testCredentialKey(),
		})
		if err != nil || !unbound.Enabled() {
			t.Fatal("unbound enabled runtime failed to assemble")
		}
		t.Cleanup(func() {
			if err := unbound.Close(); err != nil {
				t.Errorf("close unbound runtime: %v", err)
			}
		})
		endpoint, err := unbound.Configs.ApprovedSource(context.Background(), f.sourceID)
		if CodeOf(err) != CodeSourceUnavailable || endpoint.SourceID != "" {
			t.Fatal("unbound enabled runtime exposed an endpoint")
		}
		catalog, err := unbound.Catalog.Load(context.Background(), f.sourceID)
		if CodeOf(err) != CodeSourceUnavailable || len(catalog.Tables) != 0 {
			t.Fatal("unbound enabled runtime exposed a catalog")
		}
		material, err := unbound.Resolver.ResolveCredential(
			context.Background(), f.sourceID, binding.CredentialKeyID, binding.CredentialVersion,
		)
		if CodeOf(err) != CodeSourceUnavailable || material.Username != "" || material.Password != "" {
			t.Fatal("unbound enabled runtime exposed credentials")
		}
		manager := NewPGAdminAccess(unbound.Pools)
		actor := AccessAdminPrincipal{UserID: f.userID, Kind: "jwt"}
		change := testAccessChange()
		result, err := manager.Put(context.Background(), actor, change)
		if CodeOf(err) != CodePermissionDenied || result.Version != 0 || len(result.Fields) != 0 {
			t.Fatal("unbound enabled runtime issued an allow")
		}
		history, err := manager.Get(context.Background(), actor, change.Grant.Scope)
		if err != nil || history.Version != 7 || history.Denied || !history.SubjectLiveSystemAdmin {
			t.Fatal("unbound enabled runtime lost management history")
		}
		var audits int
		if err := f.admin.QueryRow(`SELECT count(*) FROM business_data_admin_audits
WHERE operation_id=$1`, change.OperationID).Scan(&audits); err != nil || audits != 0 {
			t.Fatal("unbound refused allow wrote an audit")
		}
	})
	runtime, err := BuildRuntimeAssembly(context.Background(), RuntimeAssemblyConfig{
		Assembly: AssemblyConfig{
			PersonalMCPEnabled:       true,
			BusinessFamilyConfigured: true,
			IdentityAvailable:        true,
		},
		PGDSN: f.dsn, InstanceID: "synthetic-file-runtime", SourceID: f.sourceID,
		SourceScopeFile: path, SourceScopeSHA256: digest, SystemKey: testCredentialKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := runtime.Close(); err != nil {
			t.Errorf("close runtime: %v", err)
		}
	})
	catalog, err := runtime.Catalog.Load(context.Background(), f.sourceID)
	if err != nil || len(catalog.Tables) != 9 {
		t.Fatal("approved runtime catalog unavailable")
	}
	material, err := runtime.Resolver.ResolveCredential(
		context.Background(),
		f.sourceID,
		binding.CredentialKeyID,
		binding.CredentialVersion,
	)
	if err != nil || material.Username != "synthetic-user" || material.Generation != binding.ConfigVersion {
		t.Fatal("approved direct resolver unavailable")
	}
	if runtime.Executor.serverUUIDFor(context.Background(), f.sourceID) != binding.ServerUUID {
		t.Fatal("approved execution UUID unavailable")
	}
	for _, drift := range []struct {
		name, query string
		changed     any
		approved    any
	}{
		{"port", `UPDATE business_data_sources SET port=$2 WHERE source_id=$1`, binding.Port + 1, binding.Port},
		{
			"database", `UPDATE business_data_sources SET database_name=$2 WHERE source_id=$1`,
			"other_synthetic", binding.Database,
		},
		{"tls", `UPDATE business_data_sources SET tls_mode=$2 WHERE source_id=$1`, "true", binding.TLSMode},
	} {
		t.Run("resolver_"+drift.name, func(t *testing.T) {
			if _, err := f.admin.Exec(drift.query, f.sourceID, drift.changed); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := f.admin.Exec(drift.query, f.sourceID, drift.approved); err != nil {
					t.Errorf("restore synthetic source: %v", err)
				}
			})
			material, err := runtime.Resolver.ResolveCredential(
				context.Background(), f.sourceID, binding.CredentialKeyID, binding.CredentialVersion,
			)
			if CodeOf(err) != CodeSourceUnavailable || material.Username != "" || material.Password != "" {
				t.Fatal("endpoint drift returned credentials from valid ciphertext")
			}
		})
	}
	if _, err := f.admin.Exec(`UPDATE business_data_sources SET server_uuid='other-synthetic-server' WHERE
source_id=$1`,
		f.sourceID); err != nil {
		t.Fatal(err)
	}
	material, err = runtime.Resolver.ResolveCredential(
		context.Background(),
		f.sourceID,
		binding.CredentialKeyID,
		binding.CredentialVersion,
	)
	if CodeOf(err) != CodeSourceUnavailable || material.Username != "" || material.Password != "" {
		t.Fatal("UUID drift returned credentials")
	}
	if runtime.Executor.serverUUIDFor(context.Background(), f.sourceID) != "" {
		t.Fatal("UUID drift supplied execution identity")
	}
	if _, err := runtime.Catalog.Load(context.Background(), f.sourceID); CodeOf(err) != CodeSourceUnavailable {
		t.Fatal("UUID drift exposed catalog")
	}
	manager := NewPGAdminAccess(runtime.Pools)
	actor := AccessAdminPrincipal{UserID: f.userID, Kind: "jwt"}
	change := testAccessChange()
	history, err := manager.Get(context.Background(), actor, change.Grant.Scope)
	if err != nil || history.Version != 7 || history.Denied || !history.SubjectLiveSystemAdmin {
		t.Fatal("drift blocked history")
	}
	change.Grant.Denied, change.Grant.Actions, change.Grant.Fields = true, AccessGrantActions{}, nil
	result, err := manager.Put(context.Background(), actor, change)
	if err != nil || !result.Denied || result.Version != 8 || !result.SubjectLiveSystemAdmin ||
		len(result.Fields) != 0 {
		t.Fatal("drift blocked audited revocation")
	}
	history, err = manager.Get(context.Background(), actor, change.Grant.Scope)
	if err != nil || history.Version != 8 || !history.Denied || !history.SubjectLiveSystemAdmin ||
		len(history.Fields) != 0 {
		t.Fatal("revoked history lost the audited deny snapshot")
	}
	var audits int
	if err := f.admin.QueryRow(`SELECT count(*) FROM business_data_admin_audits WHERE operation_id=$1`,
		change.OperationID).Scan(&audits); err != nil ||
		audits != 1 {
		t.Fatal("revocation audit missing")
	}
}
