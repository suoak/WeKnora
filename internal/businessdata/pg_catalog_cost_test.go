package businessdata

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPGCatalogCostMetadataValidation(t *testing.T) {
	valid := pgCatalogCost{
		rows: sql.NullInt64{Int64: 100001, Valid: true}, primary: `["id"]`, version: 3,
		source: "mysql_information_schema", estimateKind: "approximate", sourceVersion: 3,
		indexes:    `[{"name":"PRIMARY","unique":true,"columns":["id"]}]`,
		verifiedAt: sql.NullTime{Time: time.Now().Add(-time.Second), Valid: true},
	}
	newTable := func() Table {
		return Table{StableSortKey: []string{"id"}, Fields: []Field{{FieldID: "id"}}}
	}
	table := newTable()
	require.True(t, applyPGCatalogCost(&table, valid, 3, 3))
	require.Equal(t, int64(100001), table.EstimatedRows)
	require.Equal(t, []string{"id"}, table.PrimaryKey)
	require.Len(t, table.Indexes, 1)
	for _, change := range []func(*pgCatalogCost){
		func(c *pgCatalogCost) { c.version = 2 },
		func(c *pgCatalogCost) { c.sourceVersion = 2 },
		func(c *pgCatalogCost) { c.verifiedAt.Valid = false },
	} {
		cost := valid
		change(&cost)
		table := newTable()
		require.True(t, applyPGCatalogCost(&table, cost, 3, 3))
		require.Zero(t, table.EstimatedRows)
		require.Empty(t, table.Indexes)
		require.Empty(t, table.PrimaryKey)
	}
	for _, invalid := range []string{
		`null`, `[{"name":"PRIMARY","unique":true,"columns":["unknown"]}]`,
		`[{"name":"PRIMARY","unique":false,"columns":["id"]}]`,
		`[{"name":"PRIMARY","unique":true,"columns":["id","id"]}]`,
		`[{"name":"PRIMARY","unique":true,"columns":["id"],"expression":"1"}]`,
		`[{"name":"PRIMARY","unique":false,"unique":true,"columns":["id"]}]`,
		`[{"name":"other","unique":true,"columns":["id"]}]`,
		`[{"name":"PRIMARY","unique":true,"columns":["id"]},{"name":"PRIMARY","columns":["id"]}]`,
	} {
		cost := valid
		cost.indexes = invalid
		table := newTable()
		require.False(t, applyPGCatalogCost(&table, cost, 3, 3), invalid)
	}
	table = newTable()
	table.Fields[0].Nullable = true
	require.False(t, applyPGCatalogCost(&table, valid, 3, 3))
	for _, change := range []func(*pgCatalogCost){
		func(c *pgCatalogCost) { c.rows.Int64 = -1 },
		func(c *pgCatalogCost) { c.estimateKind = "exact" },
		func(c *pgCatalogCost) { c.source = "client" },
		func(c *pgCatalogCost) { c.verifiedAt.Time = time.Now().Add(time.Hour) },
		func(c *pgCatalogCost) { c.primary = `["missing"]` },
	} {
		cost := valid
		change(&cost)
		table := newTable()
		require.False(t, applyPGCatalogCost(&table, cost, 3, 3))
	}
}

func TestPGSourceCostMetadataVersionBinding(t *testing.T) {
	f := newPGFixture(t)
	ctx := context.Background()
	loader := NewPGSourceCatalog(NewPGSourceConfigs(f.control))
	load := func() Table {
		catalog, err := loader.Load(ctx, f.sourceID)
		require.NoError(t, err)
		table, ok := catalog.Table("sample_table")
		require.True(t, ok)
		return table
	}
	table := load()
	require.Zero(t, table.EstimatedRows)
	require.Empty(t, table.Indexes)
	_, err := f.admin.ExecContext(ctx, `UPDATE business_data_tables SET estimated_rows=100001,
estimated_rows_kind='approximate', cost_metadata_source='mysql_information_schema',
primary_key='["id"]', verified_indexes='[{"name":"PRIMARY","unique":true,"columns":["id"]}]',
cost_metadata_version=catalog_version, cost_metadata_source_version=3,
cost_metadata_verified_at=now() WHERE source_id=$1`, f.sourceID)
	require.NoError(t, err)
	table = load()
	require.Equal(t, int64(100001), table.EstimatedRows)
	require.Equal(t, []string{"id"}, table.PrimaryKey)
	require.Len(t, table.Indexes, 1)
	_, err = f.admin.ExecContext(ctx, `UPDATE business_data_tables SET cost_metadata_version=2
WHERE source_id=$1`, f.sourceID)
	require.NoError(t, err)
	table = load()
	require.Zero(t, table.EstimatedRows)
	require.Empty(t, table.Indexes)
	_, err = f.admin.ExecContext(ctx, `UPDATE business_data_tables SET cost_metadata_version=catalog_version,
verified_indexes='[{"name":"PRIMARY","unique":true,"columns":["missing"]}]' WHERE source_id=$1`, f.sourceID)
	require.NoError(t, err)
	_, err = loader.Load(ctx, f.sourceID)
	require.Equal(t, CodeSchemaChanged, CodeOf(err))
}

func TestPGCatalogCostMetadataPreservesBudgetRejection(t *testing.T) {
	catalog := syntheticCatalog()
	grant := syntheticGrant()
	limits := DefaultQueryLimits()
	query, err := DecodeQuery(mustJSON(t, sampleQuery(map[string]any{
		"where": map[string]any{"field": "id", "op": "eq", "value": "1"},
	})), catalog, limits)
	require.NoError(t, err)
	cost := pgCatalogCost{
		primary: `["id"]`, version: 1,
		source: "mysql_information_schema", sourceVersion: 1,
		indexes:    `[{"name":"PRIMARY","unique":true,"columns":["id"]}]`,
		verifiedAt: sql.NullTime{Time: time.Now().Add(-time.Second), Valid: true},
	}
	require.True(t, applyPGCatalogCost(&catalog.Tables[0], cost, 1, 1))
	_, err = Compile(query, catalog, grant, limits)
	require.NoError(t, err, "verified index permits static filtering; live EXPLAIN still required")
	cost.version = 2
	require.True(t, applyPGCatalogCost(&catalog.Tables[0], cost, 1, 1))
	_, err = Compile(query, catalog, grant, limits)
	require.Equal(t, CodeQueryBudgetExceeded, CodeOf(err), "stale index metadata must not authorize a filter")
}

func TestPGSourceCostMetadataMigrationRollback(t *testing.T) {
	f := newPGFixture(t)
	ctx := context.Background()
	read := func(suffix string) string {
		raw, err := os.ReadFile(filepath.Join("..", "..", "migrations", "versioned",
			"003076_business_data_cost_metadata."+suffix+".sql"))
		require.NoError(t, err)
		return string(raw)
	}
	apply := func(script string) error {
		tx, err := f.admin.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err = tx.ExecContext(ctx, script); err != nil {
			return err
		}
		return tx.Commit()
	}
	require.ErrorContains(t, apply(read("down")), "disable business data")
	inv := f.sealInvocation(t, "dededede-dede-dede-dede-dededededede", "cost-migration-drain")
	attempt, err := f.control.BeginAttempt(ctx, inv)
	require.NoError(t, err)
	lease, err := f.control.AdmitExecution(ctx, attempt, f.admissionInput())
	require.NoError(t, err)
	_, err = f.admin.ExecContext(ctx, `UPDATE business_data_sources SET enabled=false;
UPDATE business_data_policy SET enabled=false;`)
	require.NoError(t, err)
	require.ErrorContains(t, apply(read("down")), "drain business-data leases")
	_, err = f.control.Finalize(ctx, attempt, &lease, FinalizationCandidate{
		Code: CodeCanceled, Stage: StageAdmitted, Disposition: LeaseDispositionTerminal,
		RequestID: RequestID{Int: 1}, FailureRPC: map[Code][]byte{},
	})
	require.NoError(t, err)
	require.NoError(t, apply(read("down")))
	// The previous schema still supports default-off source rejection, without
	// attempting to select new metadata columns or opening a MySQL connection.
	_, err = NewPGSourceCatalog(NewPGSourceConfigs(f.control)).Load(ctx, f.sourceID)
	require.Equal(t, CodeSourceUnavailable, CodeOf(err))
	require.NoError(t, apply(read("up")))
	var rows sql.NullInt64
	var version int64
	require.NoError(t, f.admin.QueryRowContext(ctx, `SELECT estimated_rows, cost_metadata_version
FROM business_data_tables WHERE source_id=$1`, f.sourceID).Scan(&rows, &version))
	require.False(t, rows.Valid, "unknown must remain SQL NULL, never an invented zero count")
	require.Zero(t, version)
	var audits, outbox int
	require.NoError(t, f.admin.QueryRowContext(ctx,
		`SELECT count(*) FROM business_data_query_logs WHERE query_id=$1`, inv.QueryID()).Scan(&audits))
	require.NoError(t, f.admin.QueryRowContext(ctx,
		`SELECT count(*) FROM business_data_usage_outbox WHERE query_id=$1`, inv.QueryID()).Scan(&outbox))
	require.Equal(t, 1, audits, "rollback preserves audit")
	require.Equal(t, 1, outbox, "rollback preserves committed usage")
}
