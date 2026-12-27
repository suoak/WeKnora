package businessdata

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// PGSourceConfigs resolves server-approved business-data source endpoints from
// the PostgreSQL control plane (business_data_sources). It never reads or
// returns credentials: the row only carries the credential reference
// (credential_key_id / credential_version), which the secret provider resolves
// through a separately supplied, controlled resolver. Disabled, tombstoned,
// missing or generation-mismatched sources fail closed with SOURCE_UNAVAILABLE
// and no driver details.
type PGSourceConfigs struct {
	Control *PGBeginAdmission
}

// NewPGSourceConfigs builds the runtime source config provider on top of the
// reviewed PG control plane. A nil control fails closed on every call.
func NewPGSourceConfigs(control *PGBeginAdmission) *PGSourceConfigs {
	return &PGSourceConfigs{Control: control}
}

type pgSourceRow struct {
	SourceID          string
	Enabled           bool
	Tombstone         sql.NullTime
	Host              string
	Port              int
	Database          string
	TLSMode           string
	ConfigVersion     int64
	CatalogVersion    int64
	CredentialKeyID   string
	CredentialVersion int64
	ServerUUID        string
}

func (p *PGSourceConfigs) now() time.Time {
	if p != nil && p.Control != nil && p.Control.now != nil {
		return p.Control.now()
	}
	return time.Now()
}

// readSource runs one bounded business-pool transaction to read the single
// source row. It uses the dedicated business pool (never the application
// pool) and enforces the 100ms acquire / statement timeout bounds.
func (p *PGSourceConfigs) readSource(ctx context.Context, sourceID string) (pgSourceRow, error) {
	if p == nil || p.Control == nil || p.Control.pools == nil || p.Control.pools.business == nil {
		return pgSourceRow{}, codeError(CodeCoordinatorUnavailable)
	}
	if sourceID == "" || len(sourceID) > 128 || containsControl(sourceID) {
		return pgSourceRow{}, codeError(CodeSourceUnavailable)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	deadline := p.now().Add(PGStatementTimeout)
	var row pgSourceRow
	err := p.Control.pools.withBusinessTx(ctx, deadline, "",
		func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			var err error
			row, err = readSourceRowTx(txCtx, tx, sourceID, false)
			return err
		})
	if err != nil {
		if code := CodeOf(err); code.Valid() && code != CodeInvalidArguments {
			return pgSourceRow{}, codeError(code)
		}
		return pgSourceRow{}, codeError(CodeSourceUnavailable)
	}
	return row, nil
}

func readSourceRowTx(
	ctx context.Context, tx *sql.Tx, sourceID string, lock bool,
) (pgSourceRow, error) {
	row, err := readManagementSourceRowTx(ctx, tx, sourceID, lock)
	if err != nil {
		return pgSourceRow{}, err
	}
	if boundary := boundaryFromContext(ctx); boundary != nil {
		if err := boundary.scope.validateSource(row); err != nil {
			return pgSourceRow{}, err
		}
	}
	return row, nil
}

// This private existence read is only for management GET and deny/revoke.
// It never changes context or authorizes any subsequent data/catalog read.
func readManagementSourceRowTx(
	ctx context.Context, tx *sql.Tx, sourceID string, lock bool,
) (pgSourceRow, error) {
	query := `SELECT source_id, enabled, tombstone_at, host, port, database_name, tls_mode,
       config_version, catalog_version, credential_key_id, credential_version, server_uuid
FROM business_data_sources WHERE source_id = $1`
	if lock {
		query += ` FOR SHARE`
	}
	row := pgSourceRow{}
	err := tx.QueryRowContext(ctx, query, sourceID).Scan(
		&row.SourceID, &row.Enabled, &row.Tombstone, &row.Host, &row.Port,
		&row.Database, &row.TLSMode, &row.ConfigVersion, &row.CatalogVersion,
		&row.CredentialKeyID, &row.CredentialVersion, &row.ServerUUID)
	if err != nil {
		return pgSourceRow{}, err
	}
	return row, nil
}

// ApprovedSource implements SourceConfigProvider. Only an enabled, live
// (non-tombstoned) source with a valid approved endpoint is returned; the
// endpoint generation is the source config_version so every secret resolution
// and lease binding is generation-specific.
func (p *PGSourceConfigs) ApprovedSource(ctx context.Context, sourceID string) (SourceEndpoint, error) {
	row, err := p.readSource(ctx, sourceID)
	if err != nil {
		return SourceEndpoint{}, codeError(CodeSourceUnavailable)
	}
	if !row.Enabled || row.Tombstone.Valid || row.ConfigVersion < 1 || row.CatalogVersion < 1 {
		return SourceEndpoint{}, codeError(CodeSourceUnavailable)
	}
	endpoint := SourceEndpoint{
		SourceID:   sourceID,
		Generation: row.ConfigVersion,
		Network:    "tcp",
		Address:    net.JoinHostPort(row.Host, strconv.Itoa(row.Port)),
		Database:   row.Database,
		TLSMode:    row.TLSMode,
	}
	if err := endpoint.Validate(); err != nil {
		return SourceEndpoint{}, codeError(CodeSourceUnavailable)
	}
	if !validateTLSModeForLoopback(endpoint) {
		return SourceEndpoint{}, codeError(CodeSourceUnavailable)
	}
	return endpoint, nil
}

// CredentialResolver is the controlled runtime interface that turns a source
// credential reference (credential_key_id + credential_version) into in-memory
// SecretMaterial. It is provided by the deployment's secret store integration
// (never a static map in production and never read from the environment or a
// database column). Implementations must fail closed and must never log,
// serialize or embed the material in errors.
type CredentialResolver interface {
	ResolveCredential(
		ctx context.Context, sourceID, credentialKeyID string, credentialVersion int64,
	) (SecretMaterial, error)
}

type credentialRef struct {
	KeyID   string
	Version int64
}

// credentialReference reads only the credential reference columns for an
// enabled, live source whose config_version matches generation.
func (p *PGSourceConfigs) credentialReference(
	ctx context.Context, sourceID string, generation int64,
) (credentialRef, error) {
	row, err := p.readSource(ctx, sourceID)
	if err != nil {
		return credentialRef{}, codeError(CodeSourceUnavailable)
	}
	if !row.Enabled || row.Tombstone.Valid || row.ConfigVersion != generation ||
		row.ConfigVersion < 1 || row.CatalogVersion < 1 {
		return credentialRef{}, codeError(CodeSourceUnavailable)
	}
	if row.CredentialKeyID == "" || row.CredentialVersion < 1 || row.CredentialVersion > 1<<40 {
		return credentialRef{}, codeError(CodeSourceUnavailable)
	}
	return credentialRef{KeyID: row.CredentialKeyID, Version: row.CredentialVersion}, nil
}

// PGSecretProvider implements SecretProvider from the PostgreSQL source
// credential reference plus a controlled CredentialResolver. No plaintext
// fallback exists: a nil resolver, missing reference, mismatched generation or
// empty username denies with SOURCE_UNAVAILABLE.
type PGSecretProvider struct {
	Configs  *PGSourceConfigs
	Resolver CredentialResolver
}

// NewPGSecretProvider builds the runtime secret provider.
func NewPGSecretProvider(configs *PGSourceConfigs, resolver CredentialResolver) *PGSecretProvider {
	return &PGSecretProvider{Configs: configs, Resolver: resolver}
}

// Resolve implements SecretProvider. The returned material is only for the
// bounded MySQL session setup; it is never placed in errors or logs.
func (p *PGSecretProvider) Resolve(ctx context.Context, sourceID string, generation int64) (SecretMaterial, error) {
	if p == nil || p.Configs == nil || p.Resolver == nil || generation < 1 {
		return SecretMaterial{}, codeError(CodeSourceUnavailable)
	}
	ref, err := p.Configs.credentialReference(ctx, sourceID, generation)
	if err != nil {
		return SecretMaterial{}, codeError(CodeSourceUnavailable)
	}
	material, err := p.Resolver.ResolveCredential(ctx, sourceID, ref.KeyID, ref.Version)
	if err != nil {
		return SecretMaterial{}, codeError(CodeSourceUnavailable)
	}
	if material.Username == "" || material.Generation != generation || len(material.Username) > 255 ||
		len(material.Password) > 1024 || containsControl(material.Username) {
		return SecretMaterial{}, codeError(CodeSourceUnavailable)
	}
	return material, nil
}

// PGSourceCatalog loads the trusted catalog snapshot for one source from the
// PostgreSQL control plane. Only tables/fields with verified semantics and a
// matching catalog_version are admitted. Unsupported or unverified entries are
// omitted (never guessed); the resulting Catalog is re-validated and fails
// closed with SCHEMA_CHANGED if it is internally inconsistent.
//
// Relations are intentionally not loaded: the archived D0 contract does not
// define the business_data_relations.key_pairs JSON shape and all current
// relations are unverified, so joins stay rejected with RELATION_UNVERIFIED.
type PGSourceCatalog struct {
	Configs *PGSourceConfigs
}

// NewPGSourceCatalog builds the runtime catalog loader.
func NewPGSourceCatalog(configs *PGSourceConfigs) *PGSourceCatalog {
	return &PGSourceCatalog{Configs: configs}
}

// Load returns the catalog for sourceID. Disabled, tombstoned or missing
// sources fail with SOURCE_UNAVAILABLE.
func (p *PGSourceCatalog) Load(ctx context.Context, sourceID string) (Catalog, error) {
	if p == nil || p.Configs == nil || p.Configs.Control == nil ||
		p.Configs.Control.pools == nil || p.Configs.Control.pools.business == nil {
		return Catalog{}, codeError(CodeCoordinatorUnavailable)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	deadline := p.Configs.now().Add(PGStatementTimeout)
	var catalog Catalog
	err := p.Configs.Control.pools.withBusinessTx(ctx, deadline, "",
		func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			row, rerr := readSourceRowTx(txCtx, tx, sourceID, false)
			if rerr != nil {
				return codeError(CodeSourceUnavailable)
			}
			if !row.Enabled || row.Tombstone.Valid || row.CatalogVersion < 1 || row.ConfigVersion < 1 {
				return codeError(CodeSourceUnavailable)
			}
			var lerr error
			catalog, lerr = loadCatalogTx(txCtx, tx, sourceID, row.CatalogVersion, row.ConfigVersion, false)
			return lerr
		})
	if err != nil {
		if code := CodeOf(err); code.Valid() && code != CodeInvalidArguments {
			return Catalog{}, codeError(code)
		}
		return Catalog{}, codeError(CodeSourceUnavailable)
	}
	return catalog, nil
}

// loadCatalogTx builds the Catalog snapshot inside an existing transaction.
// When lock is true, table/field rows are locked FOR SHARE to keep the
// snapshot stable across the admission/finalization transaction.
func loadCatalogTx(
	ctx context.Context, tx *sql.Tx, sourceID string, catalogVersion, sourceVersion int64, lock bool,
) (Catalog, error) {
	if boundary := boundaryFromContext(ctx); boundary != nil {
		if err := boundary.scope.validateVersions(sourceID, catalogVersion, sourceVersion); err != nil {
			return Catalog{}, err
		}
	}
	if catalogVersion < 1 || sourceVersion < 1 {
		return Catalog{}, codeError(CodeSchemaChanged)
	}
	lockSQL := ""
	if lock {
		lockSQL = " FOR SHARE"
	}
	tableQuery := `SELECT table_id, physical_name, catalog_version, query_enabled,
       semantics_state, stable_sort_key::text, estimated_rows, primary_key::text,
       verified_indexes::text, cost_metadata_version, cost_metadata_verified_at,
       cost_metadata_source, estimated_rows_kind, cost_metadata_source_version
FROM business_data_tables WHERE source_id = $1 ORDER BY table_id` + lockSQL
	tRows, err := tx.QueryContext(ctx, tableQuery, sourceID)
	if err != nil {
		return Catalog{}, classifyPGError(err)
	}
	defer func() { _ = tRows.Close() }()
	catalog := Catalog{SourceID: sourceID, Version: catalogVersion}
	knownTables := make(map[string]bool)
	costs := make(map[string]pgCatalogCost)
	for tRows.Next() {
		var tableID, physicalName, semantics, stableKey string
		var rowCatalog int64
		var queryEnabled bool
		var cost pgCatalogCost
		if serr := tRows.Scan(&tableID, &physicalName, &rowCatalog, &queryEnabled,
			&semantics, &stableKey, &cost.rows, &cost.primary, &cost.indexes,
			&cost.version, &cost.verifiedAt, &cost.source, &cost.estimateKind, &cost.sourceVersion); serr != nil {
			return Catalog{}, classifyPGError(serr)
		}
		// Catalog drift or unverified semantics: omit the table, never widen.
		if rowCatalog != catalogVersion || semantics != "verified" {
			continue
		}
		key, ok := parseStableSortKey(stableKey)
		if !ok {
			continue
		}
		catalog.Tables = append(catalog.Tables, Table{
			TableID:       tableID,
			PhysicalName:  physicalName,
			Enabled:       true,
			QueryEnabled:  queryEnabled,
			StableSortKey: key,
		})
		knownTables[tableID] = true
		costs[tableID] = cost
	}
	if rerr := tRows.Err(); rerr != nil {
		_ = tRows.Close()
		return Catalog{}, classifyPGError(rerr)
	}
	_ = tRows.Close()
	if len(catalog.Tables) == 0 {
		if boundary := boundaryFromContext(ctx); boundary != nil {
			return Catalog{}, boundary.scope.validateCatalog(catalog, sourceVersion)
		}
		// Validate still requires a positive version; no tables means the
		// catalog exposes nothing and callers deny on empty visibility.
		return catalog, nil
	}
	fieldQuery := `SELECT table_id, field_id, physical_name, mysql_type, nullable, semantics_state
FROM business_data_fields WHERE source_id = $1 ORDER BY table_id, ordinal` + lockSQL
	fRows, err := tx.QueryContext(ctx, fieldQuery, sourceID)
	if err != nil {
		return Catalog{}, classifyPGError(err)
	}
	defer func() { _ = fRows.Close() }()
	fieldIndex := make(map[string]int, len(catalog.Tables))
	tableFields := make(map[string]map[string]bool, len(catalog.Tables))
	for i := range catalog.Tables {
		fieldIndex[catalog.Tables[i].TableID] = i
		tableFields[catalog.Tables[i].TableID] = make(map[string]bool)
	}
	for fRows.Next() {
		var tableID, fieldID, physicalName, mysqlType, semantics string
		var nullable bool
		if serr := fRows.Scan(&tableID, &fieldID, &physicalName, &mysqlType, &nullable, &semantics); serr != nil {
			return Catalog{}, classifyPGError(serr)
		}
		idx, ok := fieldIndex[tableID]
		if !ok || !knownTables[tableID] || semantics != "verified" {
			continue
		}
		fieldType, decimal, maxChars, ok := parseCatalogMySQLType(mysqlType)
		if !ok {
			// Unknown type: omit the field rather than guess semantics. A
			// stable key referencing it is dropped below (fail closed).
			continue
		}
		catalog.Tables[idx].Fields = append(catalog.Tables[idx].Fields, Field{
			TableID:      tableID,
			FieldID:      fieldID,
			PhysicalName: physicalName,
			Type:         fieldType,
			Decimal:      decimal,
			MaxChars:     maxChars,
			Nullable:     nullable,
			Enabled:      true,
		})
		tableFields[tableID][fieldID] = true
	}
	if rerr := fRows.Err(); rerr != nil {
		return Catalog{}, classifyPGError(rerr)
	}
	// A stable sort key must reference known, included fields; otherwise the
	// table has no verified stable key and queries/ordered paging deny.
	for i := range catalog.Tables {
		t := &catalog.Tables[i]
		if !applyPGCatalogCost(t, costs[t.TableID], catalogVersion, sourceVersion) {
			return Catalog{}, codeError(CodeSchemaChanged)
		}
		if len(t.StableSortKey) == 0 {
			continue
		}
		ok := true
		for _, fid := range t.StableSortKey {
			if !tableFields[t.TableID][fid] {
				ok = false
				break
			}
		}
		if !ok {
			t.StableSortKey = nil
		}
	}
	if err := catalog.Validate(); err != nil {
		return Catalog{}, codeError(CodeSchemaChanged)
	}
	if boundary := boundaryFromContext(ctx); boundary != nil {
		if err := boundary.scope.validateCatalog(catalog, sourceVersion); err != nil {
			return Catalog{}, err
		}
	}
	return catalog, nil
}

// parseStableSortKey strictly decodes the stable_sort_key JSONB array of field
// IDs. Anything other than a bounded array of valid logical identifiers is
// rejected (the table then has no stable key, fail closed).
func parseStableSortKey(raw string) ([]string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, true
	}
	var ids []string
	dec := json.NewDecoder(strings.NewReader(raw))
	if err := dec.Decode(&ids); err != nil {
		return nil, false
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, false
	}
	if len(ids) > 8 {
		return nil, false
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !IsValidIdentifier(id) || seen[id] {
			return nil, false
		}
		seen[id] = true
	}
	return ids, true
}

// parseCatalogMySQLType maps a single MySQL column type declaration to the
// closed D0 FieldType set. Unknown or ambiguous types are unsupported (false)
// and must be omitted by callers rather than guessed.
func parseCatalogMySQLType(raw string) (FieldType, *DecimalPrecision, int, bool) {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" {
		return "", nil, 0, false
	}
	unsigned := false
	if strings.HasSuffix(lower, " unsigned") {
		unsigned = true
		lower = strings.TrimSpace(strings.TrimSuffix(lower, " unsigned"))
	}
	base := lower
	args := ""
	hasArgs := false
	if i := strings.IndexByte(lower, '('); i >= 0 {
		if !strings.HasSuffix(lower, ")") {
			return "", nil, 0, false
		}
		base = strings.TrimSpace(lower[:i])
		args = strings.TrimSpace(lower[i+1 : len(lower)-1])
		hasArgs = true
	}
	displayWidthOK := func() bool {
		if !hasArgs {
			return true
		}
		n, ok := parseSingleIntArg(args)
		return ok && n >= 1 && n <= 255
	}
	switch base {
	case "bigint":
		if !displayWidthOK() {
			return "", nil, 0, false
		}
		if unsigned {
			return TypeBigIntUnsigned, nil, 0, true
		}
		return TypeBigInt, nil, 0, true
	case "int", "integer", "tinyint":
		if unsigned || !displayWidthOK() {
			// Only bigint unsigned is in the closed D0 type set; other
			// unsigned integer types and malformed display widths are
			// unsupported rather than guessed.
			return "", nil, 0, false
		}
		if base == "tinyint" {
			return TypeTinyInt, nil, 0, true
		}
		return TypeInt, nil, 0, true
	case "double", "float":
		if unsigned || hasArgs {
			return "", nil, 0, false
		}
		if base == "float" {
			return TypeFloat, nil, 0, true
		}
		return TypeDouble, nil, 0, true
	case "datetime":
		if unsigned {
			return "", nil, 0, false
		}
		if args == "" || args == "0" || args == "3" || args == "6" {
			if hasArgs && args == "" {
				return "", nil, 0, false
			}
			return TypeDateTime, nil, 0, true
		}
		return "", nil, 0, false
	case "decimal", "numeric":
		if unsigned || !hasArgs {
			return "", nil, 0, false
		}
		dec, ok := parseDecimalArgs(args)
		if !ok {
			return "", nil, 0, false
		}
		return TypeDecimal, dec, 0, true
	case "varchar":
		if unsigned || !hasArgs {
			return "", nil, 0, false
		}
		n, ok := parseSingleIntArg(args)
		if !ok || n < 1 || n > 65535 {
			return "", nil, 0, false
		}
		return TypeVarchar, nil, n, true
	case "text", "mediumtext", "tinytext":
		if unsigned || hasArgs {
			return "", nil, 0, false
		}
		return TypeText, nil, 0, true
	case "longtext":
		if unsigned || hasArgs {
			return "", nil, 0, false
		}
		return TypeLongText, nil, 0, true
	default:
		// char, enum, json, timestamp, date, blob and every other type are
		// not in the D0 P0 supported set: omit rather than guess.
		return "", nil, 0, false
	}
}

func parseDecimalArgs(args string) (*DecimalPrecision, bool) {
	parts := strings.Split(args, ",")
	if len(parts) != 2 {
		return nil, false
	}
	precision, ok1 := parseSingleIntArg(parts[0])
	scale, ok2 := parseSingleIntArg(parts[1])
	if !ok1 || !ok2 || precision < 1 || precision > 65 || scale < 0 || scale > precision {
		return nil, false
	}
	return &DecimalPrecision{Precision: precision, Scale: scale}, true
}

func parseSingleIntArg(raw string) (int, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 5 {
		return 0, false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, false
	}
	return n, true
}

// loadGrantTx builds the VerifiedGrant snapshot inside a transaction from the
// active (not revoked, within time window) table grants and their field
// grants. A non-empty row_policy_id is carried into TableGrant so authz fails
// closed (no row-policy AST exists in this slice). Source/catalog versions are
// supplied by the caller from the locked source row.
func loadGrantTx(
	ctx context.Context, tx *sql.Tx, userID, sourceID string, sourceVersion, catalogVersion int64,
) (VerifiedGrant, error) {
	grant := VerifiedGrant{
		UserID:         userID,
		SourceID:       sourceID,
		SourceEnabled:  true,
		CatalogVersion: catalogVersion,
		SourceVersion:  sourceVersion,
		Tables:         make(map[string]TableGrant),
	}
	if catalogVersion < 1 || sourceVersion < 1 {
		return grant, codeError(CodeSchemaChanged)
	}
	rows, err := tx.QueryContext(ctx, `
SELECT grant_id::text, table_id, actions::text, row_policy_id::text, version
FROM business_data_grants
WHERE source_id = $1 AND user_id = $2
  AND revoked_at IS NULL
  AND (not_before IS NULL OR not_before <= clock_timestamp())
  AND (expires_at IS NULL OR expires_at > clock_timestamp())
ORDER BY table_id
FOR SHARE`, sourceID, userID)
	if err != nil {
		return grant, classifyPGError(err)
	}
	defer func() { _ = rows.Close() }()
	type grantRow struct {
		id      string
		tableID string
		version int64
	}
	var grants []grantRow
	for rows.Next() {
		var id, tableID, actions string
		var rowPolicy sql.NullString
		var version int64
		if serr := rows.Scan(&id, &tableID, &actions, &rowPolicy, &version); serr != nil {
			return grant, classifyPGError(serr)
		}
		tg := TableGrant{
			Actions: TableActions{
				Discover:  jsonbBoolTrue(actions, "discover"),
				Schema:    jsonbBoolTrue(actions, "schema"),
				Query:     jsonbBoolTrue(actions, "query"),
				CountRows: jsonbBoolTrue(actions, "count_rows"),
			},
			Fields: make(map[string]FieldGrant),
		}
		if rowPolicy.Valid && rowPolicy.String != "" {
			tg.RowPolicyID = rowPolicy.String
		}
		grant.Tables[tableID] = tg
		grants = append(grants, grantRow{id: id, tableID: tableID, version: version})
		if version > grant.GrantVersion {
			grant.GrantVersion = version
		}
	}
	if rerr := rows.Err(); rerr != nil {
		_ = rows.Close()
		return grant, classifyPGError(rerr)
	}
	_ = rows.Close()
	if len(grants) == 0 || grant.GrantVersion < 1 {
		return grant, nil
	}
	for _, g := range grants {
		fRows, ferr := tx.QueryContext(ctx, `
SELECT field_id, discover, schema, project, filter, "order", "group", "join", aggregate_ops::text
FROM business_data_field_grants
WHERE grant_id = $1::uuid AND table_id = $2
ORDER BY field_id
FOR SHARE`, g.id, g.tableID)
		if ferr != nil {
			return grant, classifyPGError(ferr)
		}
		fgMap := make(map[string]FieldGrant)
		for fRows.Next() {
			var fieldID, aggOps string
			var fg FieldGrant
			if serr := fRows.Scan(&fieldID, &fg.Discover, &fg.Schema, &fg.Project,
				&fg.Filter, &fg.Order, &fg.Group, &fg.Join, &aggOps); serr != nil {
				_ = fRows.Close()
				return grant, classifyPGError(serr)
			}
			fg.AggregateOp = parseAggregateOps(aggOps)
			fgMap[fieldID] = fg
		}
		if rerr := fRows.Err(); rerr != nil {
			_ = fRows.Close()
			return grant, classifyPGError(rerr)
		}
		_ = fRows.Close()
		tg := grant.Tables[g.tableID]
		tg.Fields = fgMap
		grant.Tables[g.tableID] = tg
	}
	return grant, nil
}

func parseAggregateOps(raw string) map[string]bool {
	out := make(map[string]bool)
	var ops []string
	if json.Unmarshal([]byte(raw), &ops) != nil || len(ops) > 16 {
		return out
	}
	for _, op := range ops {
		switch op {
		case AggCount, AggMin, AggMax, AggCountDistinct, AggSum, AggAvg:
			out[op] = true
		}
	}
	return out
}
