package businessdata

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"
)

// Runtime provider/catalog/metadata-lease tests. PG-backed cases use the
// real synthetic PostgreSQL control plane (BUSINESSDATA_TEST_PG_DSN set by the
// dedicated Linux workflow); no real MySQL, network source or production
// credential is involved.

// ---- pure unit tests (always run) ----

func TestPGCatalogTypeParser(t *testing.T) {
	okCases := []struct {
		raw      string
		wantType FieldType
	}{
		{"bigint", TypeBigInt},
		{"bigint unsigned", TypeBigIntUnsigned},
		{"BIGINT(20) UNSIGNED", TypeBigIntUnsigned},
		{"int", TypeInt},
		{"int(11)", TypeInt},
		{"tinyint", TypeTinyInt},
		{"double", TypeDouble},
		{"float", TypeFloat},
		{"datetime", TypeDateTime},
		{"datetime(6)", TypeDateTime},
		{"text", TypeText},
		{"mediumtext", TypeText},
		{"longtext", TypeLongText},
		{"varchar(10000)", TypeVarchar},
		{"varchar(65535)", TypeVarchar},
		{"int(10)", TypeInt},
		{"bigint(20) unsigned", TypeBigIntUnsigned},
		{"tinyint(1)", TypeTinyInt},
	}
	for _, tc := range okCases {
		got, _, _, ok := parseCatalogMySQLType(tc.raw)
		if !ok || got != tc.wantType {
			t.Fatalf("parseCatalogMySQLType(%q)=%q ok=%v want %q", tc.raw, got, ok, tc.wantType)
		}
	}
	dec, decPrec, maxChars, ok := parseCatalogMySQLType("decimal(8,2)")
	if !ok || dec != TypeDecimal || decPrec == nil || decPrec.Precision != 8 || decPrec.Scale != 2 || maxChars != 0 {
		t.Fatalf("decimal parse got type=%q prec=%+v chars=%d ok=%v", dec, decPrec, maxChars, ok)
	}
	vc, _, chars, ok := parseCatalogMySQLType("varchar(200)")
	if !ok || vc != TypeVarchar || chars != 200 {
		t.Fatalf("varchar parse got type=%q chars=%d ok=%v", vc, chars, ok)
	}
	// Unsupported / ambiguous declarations must be omitted (false), never guessed.
	for _, bad := range []string{
		"", "char(10)", "enum('a','b')", "json", "timestamp", "date", "blob",
		"int unsigned", "double unsigned", "decimal(8)", "decimal(0,0)", "decimal(8,9)",
		"varchar", "varchar(0)", "varchar(65536)", "varchar(10) unsigned",
		"datetime(9)", "bigint unsigned unsigned", "decimal(8,2) trailing",
		"int(abc)", "int()", "int(0)", "int(256)", "int(11) unsigned",
		"bigint(abc)", "double(10,2)", "float(10,2)", "text(999)", "mediumtext(1)",
		"longtext(1)", "varchar()", "decimal()", "varchar(10000) trailing",
	} {
		if _, _, _, ok := parseCatalogMySQLType(bad); ok {
			t.Fatalf("parseCatalogMySQLType(%q) should be rejected/omitted", bad)
		}
	}
}

func TestPGStableSortKeyParser(t *testing.T) {
	okCases := map[string]int{
		`[]`:                  0,
		`["id"]`:              1,
		`["pair_a","pair_b"]`: 2,
	}
	for raw, want := range okCases {
		got, ok := parseStableSortKey(raw)
		if !ok || len(got) != want {
			t.Fatalf("parseStableSortKey(%q)=%v ok=%v want len %d", raw, got, ok, want)
		}
	}
	for _, bad := range []string{
		`[""]`, `["ID"]`, `["1id"]`, `["id","id"]`, `["id id"]`,
		`["a","b","c","d","e","f","g","h","i"]`, `{"id":1}`, `"id"`, `[1]`,
	} {
		if _, ok := parseStableSortKey(bad); ok {
			t.Fatalf("parseStableSortKey(%q) should be rejected", bad)
		}
	}
}

func TestPGAggregateOpsParser(t *testing.T) {
	ops := parseAggregateOps(`["count","min","max","sum","bogus"]`)
	if !ops[AggCount] || !ops[AggMin] || !ops[AggMax] || !ops[AggSum] || ops["bogus"] {
		t.Fatalf("aggregate ops=%v", ops)
	}
	if len(parseAggregateOps("not-json")) != 0 {
		t.Fatal("malformed aggregate_ops must yield empty map")
	}
}

func TestBusinessDataAssemblyMetadataReadiness(t *testing.T) {
	serve := NewService(AssemblyConfig{
		PersonalMCPEnabled: true, IdentityAvailable: true, BusinessFamilyConfigured: true,
	}, ServiceDependencies{})
	if serve.metadataReady() {
		t.Fatal("default service must not report metadata ready")
	}
	ctrl := &PGBeginAdmission{}
	otherCtrl := &PGBeginAdmission{}
	for _, tc := range []struct {
		name string
		svc  *Service
		want bool
	}{
		{"valid", &Service{control: ctrl, metadata: &MetadataExecutor{Control: ctrl}, sourceID: "source-1"}, true},
		{"empty source", &Service{control: ctrl, metadata: &MetadataExecutor{Control: ctrl}, sourceID: ""}, false},
		{"oversized source", &Service{
			control: ctrl, metadata: &MetadataExecutor{Control: ctrl},
			sourceID: strings.Repeat("a", 129),
		}, false},
		{"control char source", &Service{
			control: ctrl, metadata: &MetadataExecutor{Control: ctrl},
			sourceID: "source\x00x",
		}, false},
		{"mismatched control", &Service{
			control: ctrl, metadata: &MetadataExecutor{Control: otherCtrl},
			sourceID: "source-1",
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.svc.metadataReady(); got != tc.want {
				t.Fatalf("metadataReady()=%v want %v", got, tc.want)
			}
		})
	}
}

func TestPGSourceConfigsNilControlFailsClosed(t *testing.T) {
	ctx := context.Background()
	cfg := NewPGSourceConfigs(nil)
	if _, err := cfg.ApprovedSource(ctx, "source-synthetic-1"); CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("nil control ApprovedSource err=%v want SOURCE_UNAVAILABLE", err)
	}
	if _, err := cfg.ApprovedSource(ctx, ""); CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("empty sourceID ApprovedSource err=%v want SOURCE_UNAVAILABLE", err)
	}
	secrets := NewPGSecretProvider(cfg, nil)
	if _, err := secrets.Resolve(ctx, "source-synthetic-1", 3); CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("nil resolver Resolve err=%v want SOURCE_UNAVAILABLE", err)
	}
	catalog := NewPGSourceCatalog(nil)
	if _, err := catalog.Load(ctx, "source-synthetic-1"); CodeOf(err) != CodeCoordinatorUnavailable {
		t.Fatalf("nil catalog configs Load err=%v want COORDINATOR_UNAVAILABLE", err)
	}
}

// fakeCredentialResolver supplies synthetic credential material for a source
// generation. It is never used outside tests.
type fakeCredentialResolver struct {
	material SecretMaterial
	err      error
	calls    int
	lastID   string
	lastKey  string
	lastVer  int64
}

func (f *fakeCredentialResolver) ResolveCredential(
	_ context.Context, sourceID, keyID string, version int64,
) (SecretMaterial, error) {
	f.calls++
	f.lastID, f.lastKey, f.lastVer = sourceID, keyID, version
	if f.err != nil {
		return SecretMaterial{}, f.err
	}
	return f.material, nil
}

// metadataFixture adds a cols-rich field set and a second non-granted table to
// the base synthetic PG fixture for metadata/catalog tests.
func seedMetadataFixture(t *testing.T, f *pgFixture) {
	t.Helper()
	ctx := context.Background()
	execAll := func(q string, args ...any) {
		t.Helper()
		if _, err := f.admin.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("seed metadata fixture: %v", err)
		}
	}
	// Additional fields on the granted sample_table.
	fields := []struct {
		fieldID  string
		physical string
		ordinal  int
		mysql    string
		nullable bool
	}{
		{"amount", "amount", 2, "decimal(8,2)", false},
		{"label", "label", 3, "varchar(200)", false},
		{"notes", "notes", 4, "text", true},
		{"unsupported_col", "unsupported_col", 5, "enum('a','b')", false},
	}
	for _, fd := range fields {
		execAll(`INSERT INTO business_data_fields
 (source_id, table_id, field_id, ordinal, physical_name, mysql_type, nullable, encoding)
VALUES ($1, 'sample_table', $2, $3, $4, $5, $6, 'string')`,
			f.sourceID, fd.fieldID, fd.ordinal, fd.physical, fd.mysql, fd.nullable)
	}
	execAll(`INSERT INTO business_data_field_grants
 (grant_id, source_id, table_id, field_id, discover, schema, project, filter,
  "order", "group", "join", aggregate_ops)
VALUES ($1::uuid, $2, 'sample_table', 'amount', true, true, true, true,
  true, true, true, '["count","min","max"]'::jsonb)`, combinedGrantID, f.sourceID)
	execAll(`INSERT INTO business_data_field_grants
 (grant_id, source_id, table_id, field_id, discover, schema, project, filter,
  "order", "group", "join", aggregate_ops)
VALUES ($1::uuid, $2, 'sample_table', 'label', true, true, true, true,
  true, true, true, '["count","min","max"]'::jsonb)`, combinedGrantID, f.sourceID)
	execAll(`INSERT INTO business_data_field_grants
 (grant_id, source_id, table_id, field_id, discover, schema, project, filter,
  "order", "group", "join", aggregate_ops)
VALUES ($1::uuid, $2, 'sample_table', 'notes', true, false, true, false,
  false, false, false, '[]'::jsonb)`, combinedGrantID, f.sourceID)
	// A private table the user has no grant for, with verified fields and a
	// stable key. It must never be visible in list/schema outputs.
	execAll(`INSERT INTO business_data_tables (source_id, table_id, physical_name, catalog_version,
		query_enabled, stable_sort_key)
VALUES ($1, 'private_table', 'private_table', 1, true, '["id"]'::jsonb)`, f.sourceID)
	execAll(`INSERT INTO business_data_fields (source_id, table_id, field_id, ordinal,
		physical_name, mysql_type, nullable, encoding)
VALUES ($1, 'private_table', 'id', 1, 'id', 'bigint', false, 'string')`, f.sourceID)
	execAll(`INSERT INTO business_data_fields (source_id, table_id, field_id, ordinal,
		physical_name, mysql_type, nullable, encoding)
VALUES ($1, 'private_table', 'secret_note', 2, 'secret_note', 'varchar(100)', false, 'string')`,
		f.sourceID)
	// An unverified-semantics table must be omitted from the catalog entirely.
	execAll(`INSERT INTO business_data_tables (source_id, table_id, physical_name, catalog_version,
		query_enabled, semantics_state, stable_sort_key)
VALUES ($1, 'unverified_table', 'unverified_table', 1, true, 'unverified', '["id"]'::jsonb)`,
		f.sourceID)
}

func TestPGSourceProviderAndSecretResolver(t *testing.T) {
	f := newPGFixture(t)
	seedMetadataFixture(t, f)
	ctx := context.Background()
	if _, err := f.admin.ExecContext(ctx, `
UPDATE business_data_sources SET credential_key_id='synthetic-key-id', credential_version=2
WHERE source_id=$1`, f.sourceID); err != nil {
		t.Fatal(err)
	}
	configs := NewPGSourceConfigs(f.control)

	ep, err := configs.ApprovedSource(ctx, f.sourceID)
	if err != nil {
		t.Fatalf("ApprovedSource: %v", err)
	}
	if ep.SourceID != f.sourceID || ep.Generation != f.sourceGen ||
		ep.Address != "127.0.0.1:3306" || ep.Database != "synth" || ep.Network != "tcp" {
		t.Fatalf("unexpected endpoint: %+v", ep)
	}
	if _, err := configs.ApprovedSource(ctx, "source-missing"); CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("missing source err=%v want SOURCE_UNAVAILABLE", err)
	}

	// Secret resolution: reference must match the source generation; nil or
	// wrong-generation resolver output fails closed with no plaintext fallback.
	resolver := &fakeCredentialResolver{material: SecretMaterial{
		Username: "synthetic-ro", Password: "synthetic-pass", Generation: f.sourceGen,
	}}
	secrets := NewPGSecretProvider(configs, resolver)
	material, err := secrets.Resolve(ctx, f.sourceID, f.sourceGen)
	if err != nil || material.Username != "synthetic-ro" || material.Password != "synthetic-pass" {
		t.Fatalf("Resolve=%+v err=%v", material, err)
	}
	if resolver.calls != 1 {
		t.Fatalf("resolver calls=%d want 1", resolver.calls)
	}
	if _, err := secrets.Resolve(ctx, f.sourceID, f.sourceGen+1); CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("wrong generation err=%v want SOURCE_UNAVAILABLE", err)
	}
	// An enabled source cannot lose its credential reference or ciphertext:
	// the migration CHECK fails closed at the storage layer.
	if _, err := f.admin.ExecContext(ctx,
		`UPDATE business_data_sources SET credential_key_id='' WHERE source_id=$1`, f.sourceID); err == nil {
		t.Fatal("clearing credential_key_id on an enabled source must be rejected by CHECK")
	}
	if _, err := f.admin.ExecContext(ctx,
		`UPDATE business_data_sources SET credential_ciphertext=NULL WHERE source_id=$1`, f.sourceID); err == nil {
		t.Fatal("clearing credential_ciphertext on an enabled source must be rejected by CHECK")
	}
	// Missing credential reference on a disabled source must deny before the
	// resolver is consulted.
	if _, err := f.admin.ExecContext(ctx, `
UPDATE business_data_sources SET enabled=false, credential_key_id='' WHERE source_id=$1`, f.sourceID); err != nil {
		t.Fatal(err)
	}
	callsBefore := resolver.calls
	if _, err := secrets.Resolve(ctx, f.sourceID, f.sourceGen); CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("missing credential ref err=%v want SOURCE_UNAVAILABLE", err)
	}
	if resolver.calls != callsBefore {
		t.Fatal("missing credential ref must not call resolver")
	}
	// Disabled source: endpoint and secret both deny.
	if _, err := f.admin.ExecContext(ctx,
		`UPDATE business_data_sources SET enabled=false WHERE source_id=$1`, f.sourceID); err != nil {
		t.Fatal(err)
	}
	if _, err := configs.ApprovedSource(ctx, f.sourceID); CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("disabled source ApprovedSource err=%v", err)
	}
}

func TestPGSourceCatalogLoadsAuthorizedMetadata(t *testing.T) {
	f := newPGFixture(t)
	seedMetadataFixture(t, f)
	ctx := context.Background()
	configs := NewPGSourceConfigs(f.control)
	catalog, err := NewPGSourceCatalog(configs).Load(ctx, f.sourceID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if catalog.SourceID != f.sourceID || catalog.Version != f.catalogVer {
		t.Fatalf("catalog source/version mismatch: %+v", catalog)
	}
	var sample, private, unverified bool
	for _, tbl := range catalog.Tables {
		switch tbl.TableID {
		case "sample_table":
			sample = true
			if tbl.PhysicalName != "sample_table" || len(tbl.StableSortKey) != 1 ||
				tbl.StableSortKey[0] != "id" {
				t.Fatalf("sample_table metadata wrong: %+v", tbl)
			}
			if _, ok := tbl.Field("unsupported_col"); ok {
				t.Fatal("unsupported enum column must be omitted from catalog")
			}
			if fld, ok := tbl.Field("amount"); !ok || fld.Type != TypeDecimal ||
				fld.Decimal == nil || fld.Decimal.Scale != 2 {
				t.Fatalf("amount field metadata wrong: %+v", fld)
			}
		case "private_table":
			private = true
		case "unverified_table":
			unverified = true
		}
	}
	if !sample || !private || unverified {
		t.Fatalf("catalog tables sample=%v private=%v unverified=%v", sample, private, unverified)
	}
	// Private table is in the catalog for server-side authz, but the grant map
	// only includes awarded tables; Visible* must hide it.
	grant, gerr := func() (VerifiedGrant, error) {
		var g VerifiedGrant
		err := f.pools.withBusinessTx(ctx, time.Now().Add(time.Second), "",
			func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
				var lerr error
				g, lerr = loadGrantTx(txCtx, tx, f.userID, f.sourceID, f.sourceGen, f.catalogVer)
				return lerr
			})
		return g, err
	}()
	if gerr != nil {
		t.Fatalf("loadGrantTx: %v", gerr)
	}
	tables := VisibleTables(catalog, grant)
	if len(tables) != 1 || tables[0].TableID != "sample_table" {
		t.Fatalf("VisibleTables=%+v want only sample_table", tables)
	}
	fields := VisibleFields(catalog, grant, "sample_table")
	for _, fld := range fields {
		if fld.FieldID == "unsupported_col" {
			t.Fatal("unsupported enum col leaked into visible fields")
		}
		if fld.FieldID == "notes" {
			t.Fatal("notes has schema=false grant and must not be visible")
		}
	}
	if got := VisibleFields(catalog, grant, "private_table"); len(got) != 0 {
		t.Fatalf("private fields leaked: %+v", got)
	}
}

// seedSecondGrantedTable adds a second discoverable/granted table so list
// visibility includes more than one table (for partial revocation regression).
func seedSecondGrantedTable(t *testing.T, f *pgFixture) {
	t.Helper()
	ctx := context.Background()
	execAll := func(q string, args ...any) {
		t.Helper()
		if _, err := f.admin.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("seed second table: %v", err)
		}
	}
	const secondGrant = "cccccccc-cccc-cccc-cccc-cccccccccccc"
	execAll(`INSERT INTO business_data_tables (source_id, table_id, physical_name, catalog_version,
		query_enabled, stable_sort_key)
VALUES ($1, 'second_table', 'second_table', 1, true, '["id"]'::jsonb)`, f.sourceID)
	execAll(`INSERT INTO business_data_fields (source_id, table_id, field_id, ordinal,
		physical_name, mysql_type, nullable, encoding)
VALUES ($1, 'second_table', 'id', 1, 'id', 'bigint', false, 'string')`, f.sourceID)
	execAll(`INSERT INTO business_data_grants (grant_id, source_id, user_id, table_id, actions, version)
VALUES ($1::uuid, $2, $3, 'second_table',
  '{"discover":true,"schema":true,"query":true,"count_rows":false}'::jsonb, 7)`,
		secondGrant, f.sourceID, f.userID)
	execAll(`INSERT INTO business_data_field_grants
 (grant_id, source_id, table_id, field_id, discover, schema, project, filter,
  "order", "group", "join", aggregate_ops)
VALUES ($1::uuid, $2, 'second_table', 'id', true, true, true, false,
  false, false, false, '[]'::jsonb)`, secondGrant, f.sourceID)
}

// ---- PG metadata lease executor tests (real synthetic PG) ----

func metadataExecutorFor(t *testing.T, f *pgFixture) *MetadataExecutor {
	t.Helper()
	return &MetadataExecutor{Control: f.control}
}

func sealMetadataInvocation(t *testing.T, f *pgFixture, tool ToolName, queryID, eventKey string) *VerifiedInvocation {
	t.Helper()
	decoded, _ := DecodeKeyHashHex(f.keyHash)
	inv, err := SealVerifiedInvocation(PrincipalBinding{
		UserID: f.userID, KeyID: f.keyID, ExpectedKeyHash: decoded,
		EntryPoint: EntryPointExternal, ToolName: tool,
		QueryID: queryID, EventKey: eventKey, TraceID: "trace-" + queryID,
		AbsoluteDeadline: time.Now().Add(4 * time.Second),
		ClientName:       "synthetic-client", ClientVersion: "1.0", ClientSource: "test",
	})
	if err != nil {
		t.Fatalf("seal metadata invocation: %v", err)
	}
	return inv
}

func TestPGMetadataExecutorListTablesAudited(t *testing.T) {
	f := newPGFixture(t)
	seedMetadataFixture(t, f)
	ctx := context.Background()
	x := metadataExecutorFor(t, f)
	inv := sealMetadataInvocation(t, f, ToolListDataTables,
		"b0000000-0000-0000-0000-000000000001", "evt-meta-list-1")
	res, err := x.Execute(ctx, MetadataRequest{Inv: inv, RequestID: RequestID{Int: 3}, SourceID: f.sourceID})
	if err != nil || res == nil || res.Status != "succeeded" || len(res.RPCBytes) == 0 {
		t.Fatalf("list metadata result=%v err=%v", res, err)
	}
	_, payload, perr := parseRPCEnvelope(res.RPCBytes)
	if perr != nil {
		t.Fatalf("list RPC envelope: %v", perr)
	}
	if payload["status"] != "succeeded" || jsonInt(payload["schema_version"]) != 1 {
		t.Fatalf("list payload=%v", payload)
	}
	tables, _ := payload["tables"].([]any)
	if len(tables) != 1 {
		t.Fatalf("visible tables=%v want exactly sample_table", payload["tables"])
	}
	tbl, _ := tables[0].(map[string]any)
	if tbl["table_id"] != "sample_table" {
		t.Fatalf("table_id=%v", tbl["table_id"])
	}
	// Hidden private/unverified tables must never appear.
	rawText := string(res.RPCBytes)
	for _, hidden := range []string{"private_table", "unverified_table", "unsupported_col"} {
		if containsSubstring(rawText, hidden) {
			t.Fatalf("response leaked hidden identifier %q", hidden)
		}
	}
	// Audit: terminal succeeded, no SQL template/started, lease terminal,
	// outbox exactly one, caller tenant NULL.
	row := assemblyReadAudit(t, f, inv.QueryID())
	if row.status != "succeeded" || row.code != "" || !row.ended.Valid ||
		row.sqlTemplate != "" || row.sqlStarted.Valid || row.toolName != string(ToolListDataTables) {
		t.Fatalf("list audit row=%+v", row)
	}
	var leasePhase string
	var leaseSQLStarted sql.NullTime
	var terminal sql.NullTime
	if qerr := f.admin.QueryRow(`
SELECT phase, sql_started_at, terminal_at FROM business_data_query_leases WHERE query_id=$1`,
		inv.QueryID()).Scan(&leasePhase, &leaseSQLStarted, &terminal); qerr != nil {
		t.Fatal(qerr)
	}
	if leasePhase != "terminal" || !terminal.Valid || leaseSQLStarted.Valid {
		t.Fatalf("metadata lease phase=%q terminal=%v sql_started=%v",
			leasePhase, terminal.Valid, leaseSQLStarted.Valid)
	}
	if outbox, leases := assemblyOutboxAndLeaseCounts(t, f, inv.QueryID()); outbox != 1 || leases != 1 {
		t.Fatalf("metadata outbox=%d leases=%d want 1/1", outbox, leases)
	}
}

func TestPGMetadataExecutorGetSchemaFiltersUnauthorized(t *testing.T) {
	f := newPGFixture(t)
	seedMetadataFixture(t, f)
	ctx := context.Background()
	x := metadataExecutorFor(t, f)
	inv := sealMetadataInvocation(t, f, ToolGetTableSchema,
		"b0000000-0000-0000-0000-000000000002", "evt-meta-schema-1")
	res, err := x.Execute(ctx, MetadataRequest{
		Inv: inv, RequestID: RequestID{Int: 4}, SourceID: f.sourceID, TableID: "sample_table",
	})
	if err != nil || res == nil || len(res.RPCBytes) == 0 {
		t.Fatalf("schema result=%v err=%v", res, err)
	}
	_, payload, perr := parseRPCEnvelope(res.RPCBytes)
	if perr != nil {
		t.Fatal(perr)
	}
	if payload["table_id"] != "sample_table" {
		t.Fatalf("schema table_id=%v", payload["table_id"])
	}
	fieldList, _ := payload["fields"].([]any)
	ids := map[string]bool{}
	for _, item := range fieldList {
		m, _ := item.(map[string]any)
		id, _ := m["field_id"].(string)
		ids[id] = true
	}
	if !ids["id"] || !ids["amount"] || !ids["label"] {
		t.Fatalf("expected granted schema fields id/amount/label, got %v", ids)
	}
	// notes has schema=false field grant and must be omitted.
	if ids["notes"] {
		t.Fatal("notes has schema=false grant and must not be visible")
	}
	if ids["unsupported_col"] {
		t.Fatal("unsupported enum column must not be visible")
	}
	rawText := string(res.RPCBytes)
	if containsSubstring(rawText, "physical_name") || containsSubstring(rawText, "private_table") {
		t.Fatal("schema response leaked physical/private identifiers")
	}
}

func TestPGMetadataExecutorUnauthorizedDeniedAndAudited(t *testing.T) {
	f := newPGFixture(t)
	seedMetadataFixture(t, f)
	ctx := context.Background()
	x := metadataExecutorFor(t, f)
	// No grant for private_table -> denied at admission, zero payload, audited.
	inv := sealMetadataInvocation(t, f, ToolGetTableSchema,
		"b0000000-0000-0000-0000-000000000003", "evt-meta-denied-1")
	res, err := x.Execute(ctx, MetadataRequest{
		Inv: inv, RequestID: RequestID{Int: 5}, SourceID: f.sourceID, TableID: "private_table",
	})
	if res != nil || err == nil || CodeOf(err) != CodePermissionDenied {
		t.Fatalf("private table result=%v err=%v", res, err)
	}
	row := assemblyReadAudit(t, f, inv.QueryID())
	if row.status != "denied" || row.code != string(CodePermissionDenied) || !row.ended.Valid ||
		row.sqlTemplate != "" || row.sqlStarted.Valid {
		t.Fatalf("denied metadata audit row=%+v", row)
	}
	if _, leases := assemblyOutboxAndLeaseCounts(t, f, inv.QueryID()); leases != 0 {
		t.Fatalf("denied metadata created %d leases", leases)
	}
	if outbox, _ := assemblyOutboxAndLeaseCounts(t, f, inv.QueryID()); outbox != 1 {
		t.Fatalf("denied metadata outbox=%d want 1", outbox)
	}
}

func TestPGMetadataExecutorDisabledPolicyAndIsolated(t *testing.T) {
	pgTestDSN(t)
	ctx := context.Background()
	t.Run("disabled policy", func(t *testing.T) {
		f := newPGFixture(t)
		if _, err := f.admin.ExecContext(ctx,
			`UPDATE business_data_policy SET enabled=false WHERE namespace='business_data'`); err != nil {
			t.Fatal(err)
		}
		x := metadataExecutorFor(t, f)
		inv := sealMetadataInvocation(t, f, ToolListDataTables,
			"b0000000-0000-0000-0000-000000000004", "evt-meta-disabled")
		res, err := x.Execute(ctx, MetadataRequest{Inv: inv, RequestID: RequestID{Int: 1}, SourceID: f.sourceID})
		if res != nil || CodeOf(err) != CodeBusinessDataDisabled {
			t.Fatalf("disabled policy metadata res=%v err=%v", res, err)
		}
		if row := assemblyReadAudit(t, f, inv.QueryID()); row.status != "denied" ||
			row.code != string(CodeBusinessDataDisabled) || !row.ended.Valid {
			t.Fatalf("disabled policy audit row=%+v", row)
		}
	})
	t.Run("isolated policy", func(t *testing.T) {
		f := newPGFixture(t)
		inv := sealMetadataInvocation(t, f, ToolListDataTables,
			"b0000000-0000-0000-0000-000000000005", "evt-meta-iso")
		inv, err := SealVerifiedInvocation(PrincipalBinding{
			UserID: f.userID, KeyID: f.keyID, ExpectedKeyHash: func() [32]byte {
				h, _ := DecodeKeyHashHex(f.keyHash)
				return h
			}(),
			EntryPoint: EntryPointIsolated, ToolName: ToolListDataTables,
			QueryID: inv.QueryID(), EventKey: inv.EventKey(), TraceID: inv.TraceID(),
			AbsoluteDeadline: time.Now().Add(4 * time.Second),
		})
		if err != nil {
			t.Fatal(err)
		}
		x := metadataExecutorFor(t, f)
		res, err := x.Execute(ctx, MetadataRequest{Inv: inv, RequestID: RequestID{Int: 1}, SourceID: f.sourceID})
		if res != nil || CodeOf(err) != CodePermissionDenied {
			t.Fatalf("isolated metadata res=%v err=%v", res, err)
		}
	})
}

func TestPGMetadataExecutorQuotaAndFinalizeRevocation(t *testing.T) {
	pgTestDSN(t)
	ctx := context.Background()
	t.Run("second metadata call hits user concurrency", func(t *testing.T) {
		f := newPGFixture(t)
		seedMetadataFixture(t, f)
		// Hold one executing lease directly via AdmitMetadata to leave an
		// open operation lease for this user, then a second metadata call must
		// be CONCURRENCY_LIMITED and not create another lease.
		invHold := sealMetadataInvocation(t, f, ToolListDataTables,
			"b0000000-0000-0000-0000-000000000006", "evt-meta-hold")
		attempt, err := f.control.BeginAttempt(ctx, invHold)
		if err != nil {
			t.Fatal(err)
		}
		_, _, aerr := f.control.AdmitMetadata(ctx, attempt,
			MetadataAdmissionInput{SourceID: f.sourceID})
		if aerr != nil {
			t.Fatalf("admit metadata hold: %v", aerr)
		}
		x := metadataExecutorFor(t, f)
		inv := sealMetadataInvocation(t, f, ToolListDataTables,
			"b0000000-0000-0000-0000-000000000007", "evt-meta-limit")
		res, err := x.Execute(ctx, MetadataRequest{Inv: inv, RequestID: RequestID{Int: 1}, SourceID: f.sourceID})
		if res != nil || CodeOf(err) != CodeConcurrencyLimited {
			t.Fatalf("second metadata result=%v err=%v want CONCURRENCY_LIMITED", res, err)
		}
		if row := assemblyReadAudit(t, f, inv.QueryID()); row.status != "concurrency_limited" {
			t.Fatalf("limited metadata audit row=%+v", row)
		}
	})
	t.Run("grant revoked before execute denies at admission", func(t *testing.T) {
		f := newPGFixture(t)
		seedMetadataFixture(t, f)
		inv := sealMetadataInvocation(t, f, ToolListDataTables,
			"b0000000-0000-0000-0000-000000000008", "evt-meta-revoke")
		if _, err := f.admin.ExecContext(ctx,
			`UPDATE business_data_grants SET revoked_at=clock_timestamp() WHERE user_id=$1`, f.userID); err != nil {
			t.Fatal(err)
		}
		x := metadataExecutorFor(t, f)
		res, err := x.Execute(ctx, MetadataRequest{Inv: inv, RequestID: RequestID{Int: 1}, SourceID: f.sourceID})
		if res != nil || CodeOf(err) != CodePermissionDenied {
			t.Fatalf("revoked grant metadata res=%v err=%v", res, err)
		}
	})
}

// Service boundary integration: metadata tool uses the metadata executor when
// wired and stays unsupported when not.
func TestPGMetadataFinalizeRevocationDeniesAfterAdmission(t *testing.T) {
	f := newPGFixture(t)
	seedMetadataFixture(t, f)
	ctx := context.Background()
	inv := sealMetadataInvocation(t, f, ToolListDataTables,
		"b0000000-0000-0000-0000-000000000013", "evt-meta-finalize-revoke")
	attempt, err := f.control.BeginAttempt(ctx, inv)
	if err != nil {
		t.Fatal(err)
	}
	lease, _, aerr := f.control.AdmitMetadata(ctx, attempt, MetadataAdmissionInput{SourceID: f.sourceID})
	if aerr != nil {
		t.Fatalf("admit metadata: %v", aerr)
	}
	if _, rerr := f.admin.ExecContext(ctx,
		`UPDATE business_data_grants SET revoked_at=clock_timestamp() WHERE user_id=$1`, f.userID); rerr != nil {
		t.Fatal(rerr)
	}
	// Candidate success bytes exist but revocation must discard them.
	res, ferr := f.control.Finalize(ctx, attempt, &lease, FinalizationCandidate{
		Code: "", Stage: StageEncoded, CandidateRPC: []byte(`{"jsonrpc":"2.0"}`),
		Snapshot: AuthoritySnapshot{
			UserID: f.userID, SourceID: f.sourceID,
			CatalogVersion: f.catalogVer, SourceVersion: f.sourceGen, GrantVersion: f.grantVer,
		},
		Disposition: LeaseDispositionTerminal, RequestID: RequestID{Int: 1},
	})
	if ferr != nil {
		t.Fatalf("finalize: %v", ferr)
	}
	if res.Status != "revoked_before_return" || res.Code != CodeRevokedBeforeReturn || len(res.RPCBytes) != 0 {
		t.Fatalf("revoked metadata finalize status=%q code=%q bytes=%d",
			res.Status, res.Code, len(res.RPCBytes))
	}
	row := assemblyReadAudit(t, f, inv.QueryID())
	if row.status != "revoked_before_return" || !row.ended.Valid {
		t.Fatalf("revoked metadata audit row=%+v", row)
	}
	var phase string
	var terminal sql.NullTime
	if qerr := f.admin.QueryRow(
		`SELECT phase, terminal_at FROM business_data_query_leases WHERE query_id=$1`,
		inv.QueryID()).Scan(&phase, &terminal); qerr != nil {
		t.Fatal(qerr)
	}
	if phase != "terminal" || !terminal.Valid {
		t.Fatalf("revoked metadata lease phase=%q terminal=%v", phase, terminal.Valid)
	}
}

func TestPGMetadataServiceWiringAndDefaultOff(t *testing.T) {
	f := newPGFixture(t)
	seedMetadataFixture(t, f)
	ctx := context.Background()
	exec := &PGExecutor{Control: f.control}
	meta := metadataExecutorFor(t, f)

	// Metadata-only wiring: query_business_data is NOT advertised (executor
	// lacks ports), list/schema are, and Enabled() is true.
	svc := NewService(AssemblyConfig{
		PersonalMCPEnabled: true, IdentityAvailable: true, BusinessFamilyConfigured: true,
	}, ServiceDependencies{
		Control: f.control, Executor: exec, Identity: &assemblyFakeIdentity{identity: assemblyIdentityFor(t, f)},
		Metadata: meta, SourceID: f.sourceID,
	})
	if !svc.Enabled() {
		t.Fatal("metadata-wired service must be enabled")
	}
	tools := svc.Tools()
	if len(tools) != 2 || tools[0] != ToolListDataTables || tools[1] != ToolGetTableSchema {
		t.Fatalf("metadata-wired tools=%v want list_data_tables + get_data_table_schema only", tools)
	}
	in := ServiceCallInput{
		OpaqueBearer: "opaque", EntryPoint: EntryPointExternal,
		ToolName: ToolListDataTables, RequestID: RequestID{Int: 1},
	}
	res, err := svc.Call(ctx, in)
	if err != nil || res == nil || res.Status != "succeeded" || len(res.RPCBytes) == 0 {
		t.Fatalf("wired metadata call res=%v err=%v", res, err)
	}
	// Unwired (default-off metadata) still audits as unsupported, zero lease.
	svcOff := NewService(AssemblyConfig{
		PersonalMCPEnabled: true, IdentityAvailable: true, BusinessFamilyConfigured: true,
	}, ServiceDependencies{
		Control: f.control, Identity: &assemblyFakeIdentity{identity: assemblyIdentityFor(t, f)},
	})
	if svcOff.Enabled() {
		t.Fatal("service without any executor must not be enabled")
	}
	res, err = svcOff.Call(ctx, ServiceCallInput{
		OpaqueBearer: "opaque", EntryPoint: EntryPointExternal,
		ToolName: ToolListDataTables, RequestID: RequestID{Int: 1},
	})
	if res != nil || CodeOf(err) != CodeBusinessDataUnsupported {
		t.Fatalf("unwired metadata res=%v err=%v want BUSINESS_DATA_UNSUPPORTED", res, err)
	}
}

func TestPGMetadataExecutorInvalidArgumentsAudited(t *testing.T) {
	f := newPGFixture(t)
	ctx := context.Background()
	x := metadataExecutorFor(t, f)
	cases := []struct {
		name    string
		tool    ToolName
		tableID string
		source  string
	}{
		{"schema missing table", ToolGetTableSchema, "", f.sourceID},
		{"schema invalid table", ToolGetTableSchema, "Bad Table!", f.sourceID},
		{"list with table", ToolListDataTables, "sample_table", f.sourceID},
		{"missing source", ToolListDataTables, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			queryID := map[string]string{
				"schema missing table": "b0000000-0000-0000-0000-000000000009",
				"schema invalid table": "b0000000-0000-0000-0000-000000000010",
				"list with table":      "b0000000-0000-0000-0000-000000000011",
				"missing source":       "b0000000-0000-0000-0000-000000000012",
			}[tc.name]
			inv := sealMetadataInvocation(t, f, tc.tool, queryID, "evt-meta-invalid-"+tc.name)
			res, err := x.Execute(ctx, MetadataRequest{
				Inv: inv, RequestID: RequestID{Int: 1}, SourceID: tc.source, TableID: tc.tableID,
			})
			if res != nil || CodeOf(err) != CodeInvalidArguments {
				t.Fatalf("%s res=%v err=%v want INVALID_ARGUMENTS", tc.name, res, err)
			}
			row := assemblyReadAudit(t, f, inv.QueryID())
			if row.status != "invalid" || !row.ended.Valid || row.sqlTemplate != "" {
				t.Fatalf("%s audit row=%+v", tc.name, row)
			}
		})
	}
}

// Partial revocation cases: revoking one of two tables or one of several
// schema fields between AdmitMetadata and Finalize must fail closed with
// REVOKED_BEFORE_RETURN and release zero payload bytes.
func TestPGMetadataExecutorPartialRevocationDenies(t *testing.T) {
	pgTestDSN(t)
	ctx := context.Background()
	t.Run("list two tables revoke one", func(t *testing.T) {
		f := newPGFixture(t)
		seedMetadataFixture(t, f)
		seedSecondGrantedTable(t, f)
		inv := sealMetadataInvocation(t, f, ToolListDataTables,
			"c0000000-0000-0000-0000-000000000001", "evt-meta-partial-list")
		attempt, err := f.control.BeginAttempt(ctx, inv)
		if err != nil {
			t.Fatal(err)
		}
		lease, auth, aerr := f.control.AdmitMetadata(ctx, attempt,
			MetadataAdmissionInput{SourceID: f.sourceID})
		if aerr != nil {
			t.Fatalf("admit metadata: %v", aerr)
		}
		if len(VisibleTables(auth.Catalog, auth.Grant)) != 2 {
			t.Fatalf("expected 2 visible tables before revocation")
		}
		// Revoke only second_table; sample_table remains visible.
		if _, rerr := f.admin.ExecContext(ctx, `
UPDATE business_data_grants SET revoked_at = clock_timestamp()
WHERE source_id = $1 AND user_id = $2 AND table_id = 'second_table'`,
			f.sourceID, f.userID); rerr != nil {
			t.Fatal(rerr)
		}
		cand := FinalizationCandidate{
			Code: "", Stage: StageEncoded, CandidateRPC: []byte(`{"jsonrpc":"2.0","id":1}`),
			Snapshot: auth.Snapshot, TableID: "", MetadataHash: auth.VisibilityHash,
			Disposition: LeaseDispositionTerminal, RequestID: RequestID{Int: 1},
		}
		res, ferr := f.control.Finalize(ctx, attempt, &lease, cand)
		if ferr != nil {
			t.Fatalf("finalize: %v", ferr)
		}
		if res.Status != "revoked_before_return" || res.Code != CodeRevokedBeforeReturn ||
			len(res.RPCBytes) != 0 {
			t.Fatalf("partial revocation returned status=%q code=%q bytes=%d",
				res.Status, res.Code, len(res.RPCBytes))
		}
		row := assemblyReadAudit(t, f, inv.QueryID())
		if row.status != "revoked_before_return" || !row.ended.Valid {
			t.Fatalf("partial revocation audit row=%+v", row)
		}
	})
	t.Run("schema multiple fields revoke one", func(t *testing.T) {
		f := newPGFixture(t)
		seedMetadataFixture(t, f)
		inv := sealMetadataInvocation(t, f, ToolGetTableSchema,
			"c0000000-0000-0000-0000-000000000002", "evt-meta-partial-schema")
		attempt, err := f.control.BeginAttempt(ctx, inv)
		if err != nil {
			t.Fatal(err)
		}
		lease, auth, aerr := f.control.AdmitMetadata(ctx, attempt,
			MetadataAdmissionInput{SourceID: f.sourceID, TableID: "sample_table"})
		if aerr != nil {
			t.Fatalf("admit schema metadata: %v", aerr)
		}
		if len(VisibleFields(auth.Catalog, auth.Grant, "sample_table")) != 3 {
			t.Fatalf("expected 3 schema fields before revocation")
		}
		// Revoke schema grant for only amount; id/label remain schema-visible.
		if _, rerr := f.admin.ExecContext(ctx, `
UPDATE business_data_field_grants SET schema = false
WHERE grant_id = $1::uuid AND table_id = 'sample_table' AND field_id = 'amount'`,
			combinedGrantID); rerr != nil {
			t.Fatal(rerr)
		}
		cand := FinalizationCandidate{
			Code: "", Stage: StageEncoded, CandidateRPC: []byte(`{"jsonrpc":"2.0","id":1}`),
			Snapshot: auth.Snapshot, TableID: "sample_table", MetadataHash: auth.VisibilityHash,
			Disposition: LeaseDispositionTerminal, RequestID: RequestID{Int: 1},
		}
		res, ferr := f.control.Finalize(ctx, attempt, &lease, cand)
		if ferr != nil {
			t.Fatalf("finalize: %v", ferr)
		}
		if res.Status != "revoked_before_return" || res.Code != CodeRevokedBeforeReturn ||
			len(res.RPCBytes) != 0 {
			t.Fatalf("partial field revocation returned status=%q code=%q bytes=%d",
				res.Status, res.Code, len(res.RPCBytes))
		}
		row := assemblyReadAudit(t, f, inv.QueryID())
		if row.status != "revoked_before_return" || !row.ended.Valid {
			t.Fatalf("partial field audit row=%+v", row)
		}
	})
	t.Run("unchanged metadata hash still succeeds", func(t *testing.T) {
		f := newPGFixture(t)
		seedMetadataFixture(t, f)
		inv := sealMetadataInvocation(t, f, ToolListDataTables,
			"c0000000-0000-0000-0000-000000000003", "evt-meta-hash-ok")
		attempt, err := f.control.BeginAttempt(ctx, inv)
		if err != nil {
			t.Fatal(err)
		}
		lease, auth, aerr := f.control.AdmitMetadata(ctx, attempt,
			MetadataAdmissionInput{SourceID: f.sourceID})
		if aerr != nil {
			t.Fatalf("admit metadata: %v", aerr)
		}
		res, ferr := f.control.Finalize(ctx, attempt, &lease, FinalizationCandidate{
			Code: "", Stage: StageEncoded, CandidateRPC: []byte(`{"jsonrpc":"2.0","id":1}`),
			Snapshot: auth.Snapshot, MetadataHash: auth.VisibilityHash,
			Disposition: LeaseDispositionTerminal, RequestID: RequestID{Int: 1},
		})
		if ferr != nil || res.Status != "succeeded" || len(res.RPCBytes) == 0 {
			t.Fatalf("unchanged metadata finalize res=%+v err=%v", res, ferr)
		}
	})
}

// finalizeMetadataFailure must surface the authoritative Finalize code and
// query id when live revalidation overrides the originally requested code.
func TestPGMetadataFinalizeFailureReportsAuthoritativeCode(t *testing.T) {
	pgTestDSN(t)
	f := newPGFixture(t)
	seedMetadataFixture(t, f)
	ctx := context.Background()
	inv := sealMetadataInvocation(t, f, ToolListDataTables,
		"c0000000-0000-0000-0000-000000000004", "evt-meta-finalize-fail")
	attempt, err := f.control.BeginAttempt(ctx, inv)
	if err != nil {
		t.Fatal(err)
	}
	lease, auth, aerr := f.control.AdmitMetadata(ctx, attempt,
		MetadataAdmissionInput{SourceID: f.sourceID})
	if aerr != nil {
		t.Fatalf("admit metadata: %v", aerr)
	}
	if _, derr := f.admin.ExecContext(ctx,
		`UPDATE business_data_policy SET enabled=false WHERE namespace='business_data'`); derr != nil {
		t.Fatal(derr)
	}
	cand := FinalizationCandidate{
		Snapshot: auth.Snapshot, TableID: "", MetadataHash: auth.VisibilityHash,
		RequestID: RequestID{Int: 1},
	}
	x := metadataExecutorFor(t, f)
	res, ferr := x.finalizeMetadataFailure(ctx, attempt, &lease, &cand, CodeTimedOut)
	if res != nil || ferr == nil || CodeOf(ferr) != CodeBusinessDataDisabled {
		t.Fatalf("authoritative finalize failure res=%v err=%v want BUSINESS_DATA_DISABLED", res, ferr)
	}
	var be *Error
	if !errors.As(ferr, &be) || be.QueryID != inv.QueryID() {
		t.Fatalf("error missing query id: %v", ferr)
	}
	row := assemblyReadAudit(t, f, inv.QueryID())
	if row.status != "denied" || row.code != string(CodeBusinessDataDisabled) || !row.ended.Valid {
		t.Fatalf("authoritative finalize failure audit row=%+v", row)
	}
}

// Nonexistent table vs ungranted private table must be indistinguishable:
// same error code and same redacted text, both audited denied with no lease.
func TestPGMetadataExecutorExistenceOracleAndPolicies(t *testing.T) {
	pgTestDSN(t)
	ctx := context.Background()
	t.Run("nonexistent vs private indistinguishable", func(t *testing.T) {
		f := newPGFixture(t)
		seedMetadataFixture(t, f)
		x := metadataExecutorFor(t, f)
		invPrivate := sealMetadataInvocation(t, f, ToolGetTableSchema,
			"c0000000-0000-0000-0000-000000000005", "evt-meta-oracle-private")
		resPrivate, errPrivate := x.Execute(ctx, MetadataRequest{
			Inv: invPrivate, RequestID: RequestID{Int: 1}, SourceID: f.sourceID, TableID: "private_table",
		})
		invMissing := sealMetadataInvocation(t, f, ToolGetTableSchema,
			"c0000000-0000-0000-0000-000000000006", "evt-meta-oracle-missing")
		resMissing, errMissing := x.Execute(ctx, MetadataRequest{
			Inv: invMissing, RequestID: RequestID{Int: 1}, SourceID: f.sourceID, TableID: "nonexistent_table",
		})
		if resPrivate != nil || resMissing != nil ||
			CodeOf(errPrivate) != CodePermissionDenied || CodeOf(errMissing) != CodePermissionDenied {
			t.Fatalf("oracle mismatch private=%v/%v missing=%v/%v",
				resPrivate, errPrivate, resMissing, errMissing)
		}
		// Error text must be identical fixed code (+ each query id), with no
		// table identifiers or existence distinction.
		if strings.Contains(errPrivate.Error(), "private") || strings.Contains(errPrivate.Error(), "nonexistent") ||
			strings.Contains(errMissing.Error(), "private") || strings.Contains(errMissing.Error(), "nonexistent") {
			t.Fatalf("existence oracle leaked table name: %q / %q", errPrivate.Error(), errMissing.Error())
		}
		for _, id := range []string{invPrivate.QueryID(), invMissing.QueryID()} {
			row := assemblyReadAudit(t, f, id)
			if row.status != "denied" || row.code != string(CodePermissionDenied) || !row.ended.Valid ||
				row.sqlTemplate != "" || row.sqlStarted.Valid {
				t.Fatalf("oracle audit row=%+v", row)
			}
		}
	})
	t.Run("row policy table hidden fail closed", func(t *testing.T) {
		f := newPGFixture(t)
		seedMetadataFixture(t, f)
		// Attach a row policy id to the sample_table grant; row policies are
		// unsupported and must make the table invisible / denied.
		if _, err := f.admin.ExecContext(ctx, `
INSERT INTO business_data_row_policies (row_policy_id, server_template_enum, enabled)
VALUES ('dddddddd-dddd-dddd-dddd-dddddddddddd', 'synthetic_deny', true)`); err != nil {
			t.Fatal(err)
		}
		if _, err := f.admin.ExecContext(ctx, `
UPDATE business_data_grants SET row_policy_id='dddddddd-dddd-dddd-dddd-dddddddddddd'
WHERE source_id=$1 AND user_id=$2 AND table_id='sample_table'`, f.sourceID, f.userID); err != nil {
			t.Fatal(err)
		}
		x := metadataExecutorFor(t, f)
		inv := sealMetadataInvocation(t, f, ToolListDataTables,
			"c0000000-0000-0000-0000-000000000007", "evt-meta-rowpolicy")
		res, err := x.Execute(ctx, MetadataRequest{Inv: inv, RequestID: RequestID{Int: 1}, SourceID: f.sourceID})
		if res != nil || CodeOf(err) != CodePermissionDenied {
			t.Fatalf("row-policy metadata res=%v err=%v want PERMISSION_DENIED", res, err)
		}
	})
	t.Run("tombstone source denied", func(t *testing.T) {
		f := newPGFixture(t)
		seedMetadataFixture(t, f)
		if _, err := f.admin.ExecContext(ctx, `
UPDATE business_data_sources SET tombstone_at=clock_timestamp() WHERE source_id=$1`, f.sourceID); err != nil {
			t.Fatal(err)
		}
		configs := NewPGSourceConfigs(f.control)
		if _, err := configs.ApprovedSource(ctx, f.sourceID); CodeOf(err) != CodeSourceUnavailable {
			t.Fatalf("tombstoned ApprovedSource err=%v want SOURCE_UNAVAILABLE", err)
		}
		catalog := NewPGSourceCatalog(configs)
		if _, err := catalog.Load(ctx, f.sourceID); CodeOf(err) != CodeSourceUnavailable {
			t.Fatalf("tombstoned Load err=%v want SOURCE_UNAVAILABLE", err)
		}
		x := metadataExecutorFor(t, f)
		inv := sealMetadataInvocation(t, f, ToolListDataTables,
			"c0000000-0000-0000-0000-000000000008", "evt-meta-tombstone")
		res, err := x.Execute(ctx, MetadataRequest{Inv: inv, RequestID: RequestID{Int: 1}, SourceID: f.sourceID})
		if res != nil || CodeOf(err) != CodePermissionDenied {
			t.Fatalf("tombstoned metadata res=%v err=%v want PERMISSION_DENIED", res, err)
		}
	})
	t.Run("non-loopback clear TLS denied; TLS accepted", func(t *testing.T) {
		f := newPGFixture(t)
		configs := NewPGSourceConfigs(f.control)
		// Non-loopback host with empty TLSMode must fail closed.
		if _, err := f.admin.ExecContext(ctx, `
UPDATE business_data_sources SET host='10.1.2.3', tls_mode='' WHERE source_id=$1`, f.sourceID); err != nil {
			t.Fatal(err)
		}
		if _, err := configs.ApprovedSource(ctx, f.sourceID); CodeOf(err) != CodeSourceUnavailable {
			t.Fatalf("non-loopback clear TLS err=%v want SOURCE_UNAVAILABLE", err)
		}
		// Explicit TLS modes are accepted for non-loopback endpoints.
		for _, mode := range []string{"true", "skip-verify"} {
			if _, err := f.admin.ExecContext(ctx, `
UPDATE business_data_sources SET tls_mode=$2 WHERE source_id=$1`, f.sourceID, mode); err != nil {
				t.Fatal(err)
			}
			if _, err := configs.ApprovedSource(ctx, f.sourceID); err != nil {
				t.Fatalf("non-loopback TLS %q err=%v want nil", mode, err)
			}
		}
	})
}

// SecretProvider resolver error paths fail closed with no plaintext fallback.
func TestPGMetadataSecretResolverErrors(t *testing.T) {
	pgTestDSN(t)
	f := newPGFixture(t)
	ctx := context.Background()
	if _, err := f.admin.ExecContext(ctx, `
UPDATE business_data_sources SET credential_key_id='synthetic-key-id', credential_version=2
WHERE source_id=$1`, f.sourceID); err != nil {
		t.Fatal(err)
	}
	configs := NewPGSourceConfigs(f.control)
	cases := []struct {
		name  string
		error error
		mat   SecretMaterial
	}{
		{"resolver error", errors.New("synthetic resolver failure"), SecretMaterial{}},
		{"wrong generation", nil, SecretMaterial{Username: "u", Password: "p", Generation: f.sourceGen + 1}},
		{"empty username", nil, SecretMaterial{Username: "", Password: "p", Generation: f.sourceGen}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &fakeCredentialResolver{material: tc.mat, err: tc.error}
			secrets := NewPGSecretProvider(configs, resolver)
			if _, err := secrets.Resolve(ctx, f.sourceID, f.sourceGen); CodeOf(err) != CodeSourceUnavailable {
				t.Fatalf("%s Resolve err=%v want SOURCE_UNAVAILABLE", tc.name, err)
			}
		})
	}
}

func containsSubstring(haystack, needle string) bool {
	if len(needle) == 0 {
		return true
	}
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}
