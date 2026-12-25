package businessdata

import (
	"context"
	"database/sql"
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
	if f.material.Username == "" {
		return SecretMaterial{}, codeError(CodeSourceUnavailable)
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
	// Missing credential_key_id must deny before the resolver is consulted.
	if _, err := f.admin.ExecContext(ctx,
		`UPDATE business_data_sources SET credential_key_id='' WHERE source_id=$1`, f.sourceID); err != nil {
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
		t.Fatalf("metadata lease phase=%q terminal=%v sql_started=%v", leasePhase, terminal.Valid, leaseSQLStarted.Valid)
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
		if _, _, aerr := f.control.AdmitMetadata(ctx, attempt, MetadataAdmissionInput{SourceID: f.sourceID}); aerr != nil {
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
	t.Run("grant revoked after admission denies before release", func(t *testing.T) {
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
