package database

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestBusinessDataGovernanceMigrationShape is a pure file-level contract for
// the PostgreSQL-only 003075_business_data_governance migration. It runs
// without a database and pins the tables, security constraints, credential
// ciphertext column and rollback guards that the business-data control plane
// relies on. SQLite does not run this migration.
func TestBusinessDataGovernanceMigrationShape(t *testing.T) {
	root := sqliteRepoRoot(t)
	upPath := filepath.Join(root, "migrations", "versioned", "003075_business_data_governance.up.sql")
	downPath := filepath.Join(root, "migrations", "versioned", "003075_business_data_governance.down.sql")
	upRaw, err := os.ReadFile(upPath)
	require.NoError(t, err)
	downRaw, err := os.ReadFile(downPath)
	require.NoError(t, err)
	up := strings.ToLower(string(upRaw))
	down := strings.ToLower(string(downRaw))

	for _, table := range []string{
		"business_data_sources",
		"business_data_tables",
		"business_data_fields",
		"business_data_relations",
		"business_data_row_policies",
		"business_data_grants",
		"business_data_field_grants",
		"business_data_policy",
		"business_data_quota_state",
		"business_data_query_starts",
		"business_data_query_leases",
		"business_data_query_logs",
		"business_data_usage_outbox",
		"business_data_admin_audits",
		"business_data_cleanup_runs",
	} {
		require.Contains(t, up, "create table if not exists "+table, table)
		require.Contains(t, down, "drop table if exists "+table, table)
	}

	// Required indexes (control-plane lock/count queries and outbox poll).
	for _, index := range []string{
		"idx_bd_grants_active_user_source",
		"idx_bd_query_starts_window",
		"idx_bd_leases_namespace_phase",
		"idx_bd_leases_namespace_user_phase",
		"idx_bd_leases_expires_active",
		"idx_bd_query_logs_started_at",
		"idx_bd_query_logs_status_started",
		"idx_bd_query_logs_unended",
		"idx_bd_outbox_pending_next",
	} {
		require.Contains(t, up, "create index if not exists "+index, index)
	}

	// Columns read/written by the control plane must exist in the formal DDL.
	for _, column := range []string{
		"source_id text primary key",
		"logical_id varchar(64) not null unique",
		"server_uuid varchar(128) not null",
		"credential_key_id text not null default ''",
		"credential_version bigint not null default 1",
		"credential_ciphertext bytea",
		"config_version bigint not null",
		"catalog_version bigint not null",
		"tombstone_at timestamptz",
		"query_enabled boolean not null default false",
		"semantics_state text not null default 'verified'",
		"stable_sort_key jsonb not null default '[]'::jsonb",
		"unique (source_id, table_id, ordinal)",
		"unique (source_id, user_id, table_id)",
		"unique (grant_id, source_id, table_id)",
		"primary key (grant_id, field_id)",
		"primary key (source_id, relation_id)",
		"request_id_kind varchar(16) not null default 'string'",
		"delivery_state varchar(16) not null default 'pending'",
		"terminal_version bigint not null default 0",
		"dispatch_intent_at timestamptz",
		"sql_started_at timestamptz",
		"termination_confirmed_at timestamptz",
		"evidence_id text not null default ''",
		"evidence jsonb",
		"quarantine_reason text not null default ''",
		"projection jsonb not null",
		"next_attempt_at timestamptz not null default now()",
		"last_code varchar(64) not null default ''",
		"delivered_at timestamptz",
		"parent_operation_id varchar(128) not null default ''",
		"fixed_cutoff timestamptz not null",
		"cursor_time timestamptz",
		"cursor_id varchar(128)",
		"deleted_logs bigint not null default 0",
	} {
		require.Contains(t, up, column, column)
	}

	// Credential storage: ciphertext reference only, never a plaintext column,
	// and enabled sources must carry a non-empty ciphertext + key id/version.
	require.Contains(t, up, "credential_ciphertext bytea")
	require.NotContains(t, up, "credential_password")
	require.NotContains(t, up, "password text")
	require.NotContains(t, up, "password varchar")
	require.Contains(t, up, "octet_length(credential_ciphertext) > 0")
	require.Contains(t, up, "length(credential_key_id) > 0")
	require.Contains(t, up, "credential_version > 0")

	// Policy defaults and bounds mirror internal/businessdata/config.go.
	for _, fragment := range []string{
		"namespace varchar(64) primary key",
		"enabled boolean not null default false",
		"allowed_origins jsonb not null default '[]'::jsonb",
		"global_qps integer not null default 3",
		"global_qps between 1 and 3",
		"max_concurrent_queries integer not null default 3",
		"max_concurrent_queries between 1 and 3",
		"per_user_max_concurrent_queries integer not null default 1",
		"per_user_max_concurrent_queries between 1 and 1",
		"max_result_bytes integer not null default 262144",
		"max_rows integer not null default 1000",
		"query_timeout_seconds integer not null default 5",
		"max_open_connections integer not null default 5",
		"max_idle_connections integer not null default 2",
		"audit_required boolean not null default true",
		"audit_required = true",
		"retain_days integer not null default 90",
		"allow_isolated_access boolean not null default false",
		"per_user_max_concurrent_queries <= max_concurrent_queries",
		"max_idle_connections <= max_open_connections",
	} {
		require.Contains(t, up, fragment, fragment)
	}

	// Query log status CHECK covers every state the control plane can write.
	for _, status := range []string{
		"'started'", "'executing'", "'interrupted'", "'denied'", "'invalid'",
		"'rate_limited'", "'concurrency_limited'", "'coordinator_unavailable'",
		"'succeeded'", "'truncated'", "'timed_out'", "'canceled'",
		"'source_error'", "'output_error'", "'revoked_before_return'",
	} {
		require.Contains(t, up, status, status)
	}

	// Lease phase/dispatch-state checks and outbox conflict states.
	require.Contains(t, up, "phase in ('executing', 'terminating', 'quarantined', 'terminal')")
	require.Contains(t, up, "dispatch_state in ('not_sent', 'possibly_sent', 'sent', 'unknown')")
	require.Contains(t, up, "state in ('pending', 'sent', 'conflicting')")
	require.Contains(t, up, "(phase = 'terminal') = (terminal_at is not null)")

	// identity_only is appended to tenant_api_keys with a fail-closed CHECK and
	// no UPDATE of existing rows.
	require.Contains(t, up, "add column if not exists identity_only boolean not null default false")
	require.Contains(t, up, "chk_tenant_api_keys_identity_only")
	require.Contains(t, up, "identity_only = false or")
	require.Contains(t, up, "personal_scope_mode = 'fixed'")
	require.Contains(t, up, "capabilities = '[]'::jsonb")
	require.Contains(t, up, "knowledge_base_ids = '[]'::jsonb")
	require.NotContains(t, up, "update tenant_api_keys set")

	// Rollback refuses to destroy audit, active lease, outbox or identity data.
	for _, guard := range []string{
		"business_data_query_logs",
		"business_data_admin_audits",
		"business_data_query_leases",
		"business_data_usage_outbox",
		"identity_only = true",
		"raise exception",
		"drop constraint if exists chk_tenant_api_keys_identity_only",
		"drop column if exists identity_only",
	} {
		require.Contains(t, down, guard, guard)
	}
	require.Less(t,
		strings.Index(down, "alter table tenant_api_keys drop column"),
		strings.Index(down, "drop table if exists business_data_sources"),
		"dependent control-plane tables must be dropped after the key column rollback",
	)

	// Migration map metadata: versioned latest advanced, SQLite explicitly not
	// applicable, immutable history untouched.
	manifest := loadMigrationManifest(t, root)
	require.GreaterOrEqual(t, manifest.Dialects.Versioned.CurrentLatest, 3075)
	require.Equal(t, 3073, manifest.Dialects.SQLite.CurrentLatest)
	var found bool
	for _, parity := range manifest.LogicalParity {
		if parity.LogicalID == "business_data_governance" {
			found = true
			require.Equal(t, 3075, parity.Versioned)
			require.Nil(t, parity.SQLite)
			require.NotEmpty(t, parity.SQLiteNote)
		}
	}
	require.True(t, found, "logical_parity must register business_data_governance")
}
