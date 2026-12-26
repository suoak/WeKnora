package businessdata

import (
	"context"
	"strings"
	"testing"
)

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
		CredentialVersion: row.CredentialVersion,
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
