package businessdata

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestRuntimeTrustedSourceScopeRequiresNineTables(t *testing.T) {
	for _, count := range []int{1, 8, 9, 10} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			seed, _, _ := syntheticSourceScope(t)
			var mappings []SourceTableMapping
			for i := 0; i < count; i++ {
				name := fmt.Sprintf("synthetic_%d", i)
				mappings = append(
					mappings,
					SourceTableMapping{TableID: name, PhysicalName: name, Fields: map[string]string{"id": "id"}},
				)
			}
			scope, err := NewTrustedSourceScope(seed.binding, strings.Repeat("1", 64), mappings)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			_, err = BuildRuntimeAssembly(context.Background(), RuntimeAssemblyConfig{
				Assembly: AssemblyConfig{
					PersonalMCPEnabled:       true,
					BusinessFamilyConfigured: true,
					IdentityAvailable:        true,
				},
				PGDSN: "postgres://synthetic@127.0.0.1:1/synthetic", InstanceID: "synthetic",
				SourceID:    seed.binding.SourceID,
				SourceScope: scope, SystemKeyFunc: func() []byte { calls++; return nil },
			})
			if CodeOf(err) != CodeSourceUnavailable || (calls == 1) != (count == 9) {
				t.Fatalf("count=%d key reads=%d code=%s", count, calls, CodeOf(err))
			}
		})
	}
}

func TestTrustedSourceScopeUnboundCompiledOutputRefusedBeforeSQL(t *testing.T) {
	ctx := context.WithValue(context.Background(), sourceBoundaryKey{}, &sourceBoundary{})
	denied, err := revalidateCompiledAuthority(ctx, nil, nil, FinalizationCandidate{
		Snapshot: AuthoritySnapshot{SourceID: "synthetic", CatalogVersion: 1, SourceVersion: 1},
	})
	if !denied || err != nil {
		t.Fatal("unbound query output bypassed source boundary")
	}
}

func TestTrustedSourceScopeHistoryReadCannotAuthorizeData(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	mock.ExpectBegin()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), sourceBoundaryKey{}, &sourceBoundary{})
	for i := 0; i < 2; i++ {
		mock.ExpectQuery("SELECT source_id, enabled, tombstone_at").WillReturnRows(sqlmock.NewRows([]string{
			"id", "enabled", "tombstone", "host", "port", "database", "tls",
			"config", "catalog", "key", "key_version", "uuid",
		}).AddRow("synthetic", true, nil, "127.0.0.1", 3306, "synthetic", "false", 1, 1, "key", 1, "synthetic-server"))
		if i == 0 {
			if _, err := readManagementSourceRowTx(ctx, tx, "synthetic", true); err != nil {
				t.Fatal(err)
			}
		} else if _, err := readSourceRowTx(ctx, tx, "synthetic", true); CodeOf(err) != CodeSourceUnavailable {
			t.Fatal("existence read authorized data")
		}
	}
	if _, err := loadCatalogTx(ctx, nil, "synthetic", 1, 1, false); CodeOf(err) != CodeSourceUnavailable {
		t.Fatal("existence read authorized catalog")
	}
	mock.ExpectRollback()
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestTrustedSourceScopeUnboundAdmissionRollsBackBeforeLease(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	pools := &PGPools{
		business:       db,
		maintenance:    db,
		bizSlots:       make(chan struct{}, 4),
		now:            time.Now,
		sourceBoundary: &sourceBoundary{},
	}
	control, err := NewPGBeginAdmission(pools, "synthetic", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	f := &pgFixture{userID: "synthetic-owner", keyID: 42, keyHash: syntheticKeyHashHex}
	inv := f.sealInvocation(t, "11111111-1111-1111-1111-111111111111", "scope-admission")
	attempt := AttemptHandle{inv: inv, instance: control.instance, boot: control.boot}
	mock.ExpectBegin()
	mock.ExpectExec("SET LOCAL lock_timeout").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("SET LOCAL statement_timeout").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT is_active, is_system_admin, deleted_at FROM users").
		WillReturnRows(sqlmock.NewRows([]string{"active", "admin", "deleted"}).AddRow(true, true, nil))
	mock.ExpectQuery("SELECT owner_user_id, key_hash, revoked_at, expires_at, clock_timestamp").
		WillReturnRows(sqlmock.NewRows([]string{
			"owner", "hash", "revoked",
			"expires", "now",
		}).AddRow(f.userID, f.keyHash, nil, nil,
			time.Now()))
	mock.ExpectRollback()
	lease, err := control.AdmitExecution(context.Background(), attempt, AdmissionInput{
		SourceID: "synthetic", TableID: "sample", CatalogVersion: 1, SourceVersion: 1, GrantVersion: 1,
		References: []Reference{{Use: UseQuery, TableID: "sample", Position: "table"}},
	})
	if CodeOf(err) != CodePermissionDenied || lease.valid() {
		t.Fatal("unbound admission created authority")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestTrustedSourceScopeNineTableExactSet(t *testing.T) {
	for _, mutate := range []struct {
		name   string
		change func(*Catalog)
	}{
		{"approved", func(*Catalog) {}},
		{"missing_table", func(c *Catalog) { c.Tables = c.Tables[:8] }},
		{"extra_table", func(c *Catalog) { c.Tables = append(c.Tables, Table{TableID: "outside"}) }},
		{"duplicate_table", func(c *Catalog) { c.Tables[8] = c.Tables[0] }},
		{"missing_field", func(c *Catalog) { c.Tables[8].Fields = c.Tables[8].Fields[:1] }},
		{"duplicate_field", func(c *Catalog) { c.Tables[8].Fields[1] = c.Tables[8].Fields[0] }},
		{"physical_table", func(c *Catalog) { c.Tables[8].PhysicalName = "outside" }},
		{"physical_field", func(c *Catalog) { c.Tables[8].Fields[1].PhysicalName = "outside" }},
	} {
		t.Run(mutate.name, func(t *testing.T) {
			seed, _, _ := syntheticSourceScope(t)
			var mappings []SourceTableMapping
			catalog := Catalog{SourceID: seed.binding.SourceID, Version: 1}
			for i := 0; i < 9; i++ {
				name := fmt.Sprintf("synthetic_%d", i)
				mappings = append(
					mappings,
					SourceTableMapping{
						TableID:      name,
						PhysicalName: name,
						Fields:       map[string]string{"id": "id", "label": "label"},
					},
				)
				catalog.Tables = append(
					catalog.Tables,
					Table{TableID: name, PhysicalName: name, Fields: []Field{{FieldID: "id"}, {FieldID: "label"}}},
				)
			}
			scope, err := NewTrustedSourceScope(seed.binding, strings.Repeat("1", 64), mappings)
			if err != nil {
				t.Fatal(err)
			}
			mutate.change(&catalog)
			err = scope.validateCatalog(catalog, 1)
			if (err == nil) != (mutate.name == "approved") {
				t.Fatalf("code=%s", CodeOf(err))
			}
		})
	}
}

func TestTrustedSourceScopeEmptyLiveCatalogRejected(t *testing.T) {
	scope, _, _ := syntheticSourceScope(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	mock.ExpectBegin()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery("SELECT table_id, physical_name, catalog_version, query_enabled").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "physical", "version", "query", "semantics", "stable", "rows", "primary", "indexes",
			"cost_version", "verified_at", "provenance", "kind", "source_version",
		}))
	ctx := context.WithValue(context.Background(), sourceBoundaryKey{}, &sourceBoundary{scope: scope})
	if _, err := loadCatalogTx(ctx, tx, scope.binding.SourceID, 1, 1, false); CodeOf(err) != CodeSourceUnavailable {
		t.Fatal("empty live mapping admitted")
	}
	mock.ExpectRollback()
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func syntheticSourceScope(t *testing.T) (*TrustedSourceScope, pgSourceRow, Catalog) {
	t.Helper()
	row := pgSourceRow{
		SourceID: "source-synthetic-1", Enabled: true, Host: "127.0.0.1", Port: 3306,
		Database: "synthetic_test", TLSMode: "false", ConfigVersion: 1, CatalogVersion: 1,
		CredentialKeyID: "synthetic-key", CredentialVersion: 1, ServerUUID: "synthetic-server",
	}
	mapping := SourceTableMapping{
		TableID: "logical_table", PhysicalName: "physical_table",
		Fields: map[string]string{"logical_id": "physical_id"},
	}
	scope, err := NewTrustedSourceScope(SourceScopeBinding{
		SourceID: row.SourceID, Host: row.Host,
		Port: row.Port, Database: row.Database, TLSMode: row.TLSMode, ConfigVersion: 1, CatalogVersion: 1,
		CredentialKeyID: row.CredentialKeyID, CredentialVersion: 1, ServerUUID: row.ServerUUID,
	},
		strings.Repeat("1", 64), []SourceTableMapping{mapping})
	if err != nil {
		t.Fatal(err)
	}
	// Mutation of the caller's maps must not widen the installed scope.
	mapping.Fields["unapproved"] = "unapproved"
	catalog := Catalog{SourceID: row.SourceID, Version: 1, Tables: []Table{{
		TableID:      "logical_table",
		PhysicalName: "physical_table", Fields: []Field{{FieldID: "logical_id", PhysicalName: "physical_id"}},
	}}}
	return scope, row, catalog
}

func TestTrustedSourceScopeRequiresExactPhysicalAndSourceBinding(t *testing.T) {
	scope, row, catalog := syntheticSourceScope(t)
	if err := scope.validateSource(row); err != nil {
		t.Fatal(err)
	}
	if err := scope.validateCatalog(catalog, 1); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*pgSourceRow){
		func(r *pgSourceRow) { r.SourceID = "another_valid_source" },
		func(r *pgSourceRow) { r.Host = "another.valid.host" },
		func(r *pgSourceRow) { r.Port++ },
		func(r *pgSourceRow) { r.Database = "another_valid_database" },
		func(r *pgSourceRow) { r.TLSMode = "true" },
		func(r *pgSourceRow) { r.ConfigVersion++ },
		func(r *pgSourceRow) { r.CatalogVersion++ },
		func(r *pgSourceRow) { r.CredentialKeyID = "other_key" },
		func(r *pgSourceRow) { r.CredentialVersion++ },
		func(r *pgSourceRow) { r.ServerUUID = "other-synthetic-server" },
	} {
		bad := row
		mutate(&bad)
		if CodeOf(scope.validateSource(bad)) != CodeSourceUnavailable {
			t.Fatal("source substitution allowed")
		}
	}
	for _, mutate := range []func(*Catalog){
		func(c *Catalog) { c.SourceID = "another_valid_source" },
		func(c *Catalog) { c.Version++ },
		func(c *Catalog) { c.Tables[0].TableID = "other_valid_table" },
		func(c *Catalog) { c.Tables[0].PhysicalName = "other_valid_physical" },
		func(c *Catalog) { c.Tables[0].Fields[0].PhysicalName = "other_valid_column" },
		func(c *Catalog) { c.Tables[0].Fields[0].FieldID = "other_valid_field" },
		func(c *Catalog) { c.Tables[0].Fields = append(c.Tables[0].Fields, Field{FieldID: "unapproved"}) },
		func(c *Catalog) { c.Tables = nil },
		func(c *Catalog) { c.Tables[0].Fields = nil },
	} {
		_, _, bad := syntheticSourceScope(t)
		mutate(&bad)
		if CodeOf(scope.validateCatalog(bad, 1)) != CodeSourceUnavailable {
			t.Fatal("mapping substitution allowed")
		}
	}
	if CodeOf(scope.validateCatalog(catalog, 2)) != CodeSourceUnavailable {
		t.Fatal("stale source generation")
	}
	if CodeOf((*TrustedSourceScope)(nil).validateCatalog(catalog, 1)) != CodeSourceUnavailable {
		t.Fatal("nil scope allowed data")
	}
}

func TestTrustedSourceScopeMissingBindingRejectsBeforeCatalogSQL(t *testing.T) {
	ctx := context.WithValue(context.Background(), sourceBoundaryKey{}, &sourceBoundary{})
	// Nil tx deliberately proves that a missing approval cannot access SQL.
	result, err := loadCatalogTx(ctx, nil, "synthetic-source", 1, 1, false)
	if CodeOf(err) != CodeSourceUnavailable || len(result.Tables) != 0 {
		t.Fatal("unbound catalog not closed")
	}
	if err := validateTrustedSourceTx(ctx, nil, "synthetic-source", 1, 1, "synthetic", nil); CodeOf(
		err,
	) != CodeSourceUnavailable {
		t.Fatal("unbound admission/finalization admitted")
	}
}

func TestTrustedSourceScopeUnapprovedQueryReferencesRefusedBeforeSQL(t *testing.T) {
	scope, _, _ := syntheticSourceScope(t)
	ctx := context.WithValue(context.Background(), sourceBoundaryKey{}, &sourceBoundary{scope: scope})
	for _, tc := range []struct {
		table string
		refs  []Reference
	}{
		{"outside_table", nil},
		{"logical_table", []Reference{{TableID: "outside_table"}}},
		{"logical_table", []Reference{{FieldID: "outside_field"}}},
		{"logical_table", []Reference{{RelationID: "outside_relation"}}},
	} {
		if err := validateTrustedSourceTx(ctx, nil, scope.binding.SourceID, 1, 1, tc.table, tc.refs); CodeOf(
			err,
		) != CodeSourceUnavailable {
			t.Fatal("unapproved query reference reached SQL")
		}
	}
}

func TestTrustedSourceScopeInvalidManifest(t *testing.T) {
	scope, _, _ := syntheticSourceScope(t)
	for _, digest := range []string{"", strings.Repeat("0", 64), strings.Repeat("z", 64)} {
		valid := []SourceTableMapping{scope.tables["logical_table"]}
		if _, err := NewTrustedSourceScope(scope.binding, digest, valid); CodeOf(err) != CodeSourceUnavailable {
			t.Fatal("invalid evidence admitted")
		}
	}
	for _, maps := range [][]SourceTableMapping{
		nil,
		{{TableID: "valid", PhysicalName: "valid", Fields: map[string]string{"x": "same", "y": "same"}}},
		{{TableID: "valid", PhysicalName: "valid", Fields: map[string]string{"x": "column;SQL"}}},
		{
			{TableID: "valid", PhysicalName: "valid", Fields: map[string]string{"x": "x"}},
			{TableID: "valid", PhysicalName: "other", Fields: map[string]string{"x": "x"}},
		},
	} {
		_, err := NewTrustedSourceScope(scope.binding, strings.Repeat("1", 64), maps)
		if CodeOf(err) != CodeSourceUnavailable {
			t.Fatal("invalid mapping admitted")
		}
	}
}

func TestTrustedSourceScopePoolPropagationAndLiveSourceRead(t *testing.T) {
	for _, bound := range []bool{false, true} {
		t.Run(map[bool]string{false: "unbound", true: "bound"}[bound], func(t *testing.T) {
			scope, row, _ := syntheticSourceScope(t)
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			boundary := &sourceBoundary{}
			if bound {
				boundary.scope = scope
			}
			pools := &PGPools{business: db, bizSlots: make(chan struct{}, 4), now: time.Now, sourceBoundary: boundary}
			mock.ExpectBegin()
			mock.ExpectExec("SET LOCAL lock_timeout").WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectExec("SET LOCAL statement_timeout").WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectQuery("SELECT source_id, enabled, tombstone_at").WillReturnRows(sqlmock.NewRows(
				[]string{
					"id", "enabled", "tombstone", "host", "port", "database", "tls",
					"config", "catalog", "key", "key_version", "uuid",
				}).
				AddRow(row.SourceID, true, nil, row.Host, row.Port, row.Database,
					row.TLSMode, 1, 1, row.CredentialKeyID, 1, row.ServerUUID))
			if bound {
				mock.ExpectCommit()
			} else {
				mock.ExpectRollback()
			}
			err = pools.withBusinessTx(context.Background(), time.Now().Add(time.Second), "",
				func(ctx context.Context, tx *sql.Tx, _ pgTxTiming) error {
					if boundaryFromContext(ctx) != boundary {
						t.Fatal("pool lost deployment boundary")
					}
					_, err := readSourceRowTx(ctx, tx, row.SourceID, false)
					return err
				})
			if bound && err != nil || !bound && CodeOf(err) != CodeSourceUnavailable {
				t.Fatalf("code=%s", CodeOf(err))
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTrustedSourceScopeVerifiedPGMappingCannotEscape(t *testing.T) {
	for _, physical := range []string{"physical_table", "other_valid_table"} {
		t.Run(physical, func(t *testing.T) {
			scope, _, _ := syntheticSourceScope(t)
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			mock.ExpectBegin()
			tx, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			mock.ExpectQuery("SELECT table_id, physical_name, catalog_version, query_enabled").
				WillReturnRows(sqlmock.NewRows([]string{
					"id", "physical", "version", "query", "semantics", "stable",
					"rows", "primary", "indexes", "cost_version", "verified_at", "provenance",
					"kind", "source_version",
				}).
					AddRow("logical_table", physical, 1, true, "verified", `["logical_id"]`,
						nil, `[]`, `[]`, 0, nil, "", "", 0))
			mock.ExpectQuery("SELECT table_id, field_id, physical_name, mysql_type, nullable, semantics_state").
				WillReturnRows(sqlmock.NewRows([]string{"table", "field", "physical", "type", "nullable", "semantics"}).
					AddRow("logical_table", "logical_id", "physical_id", "bigint", false, "verified"))
			ctx := context.WithValue(context.Background(), sourceBoundaryKey{}, &sourceBoundary{scope: scope})
			catalog, err := loadCatalogTx(ctx, tx, scope.binding.SourceID, 1, 1, false)
			if physical == "physical_table" {
				if err != nil || len(catalog.Tables) != 1 {
					t.Fatalf("approved mapping code=%s", CodeOf(err))
				}
			} else if CodeOf(err) != CodeSourceUnavailable || len(catalog.Tables) != 0 {
				t.Fatal("verified and well-formed outside mapping leaked through real loader")
			}
			mock.ExpectRollback()
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTrustedSourceScopeUnboundAdminAllowRefusedBeforeWrite(t *testing.T) {
	pools, mock := reviewPools(t)
	pools.sourceBoundary = &sourceBoundary{}
	reviewUnboundAdminAllow(t, pools, mock)
}

func reviewUnboundAdminAllow(t *testing.T, pools *PGPools, mock sqlmock.Sqlmock) {
	t.Helper()
	change := testAccessChange()
	mock.ExpectBegin()
	mock.ExpectExec("SET LOCAL lock_timeout").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("SET LOCAL statement_timeout").WillReturnResult(sqlmock.NewResult(0, 0))
	for _, owner := range []string{"synthetic-actor", change.Grant.Scope.UserID} {
		mock.ExpectQuery("SELECT is_active, is_system_admin, deleted_at FROM users").WithArgs(owner).
			WillReturnRows(sqlmock.NewRows([]string{"active", "admin", "deleted"}).AddRow(true, true, nil))
	}
	mock.ExpectExec("SELECT pg_advisory_xact_lock").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT actor,action,target,redacted_after::text").
		WillReturnRows(sqlmock.NewRows([]string{"actor", "action", "target", "after"}))
	mock.ExpectQuery("SELECT source_id, enabled, tombstone_at").WillReturnRows(sqlmock.NewRows(
		[]string{
			"id", "enabled", "tombstone", "host", "port", "database", "tls",
			"config", "catalog", "key", "key_version", "uuid",
		}).
		AddRow(change.Grant.Scope.SourceID, true, nil, "127.0.0.1",
			3306, "synthetic_test", "false", 1, 1, "key", 1, "synthetic-server"),
	)
	mock.ExpectRollback()
	result, err := NewPGAdminAccess(pools).Put(context.Background(),
		AccessAdminPrincipal{UserID: "synthetic-actor", Kind: "jwt"}, change)
	if CodeOf(err) != CodePermissionDenied || result.Version != 0 || len(result.Fields) != 0 {
		t.Fatal("unbound runtime allowed a grant or exposed a candidate receipt")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
