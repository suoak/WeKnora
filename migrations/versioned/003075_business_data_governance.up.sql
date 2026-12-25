-- Business-data governance schema (PostgreSQL-only) and the immutable
-- tenant_api_keys.identity_only credential category. Lite/SQLite never runs
-- this migration and keeps its existing schema; business data is unsupported
-- there. This migration does not seed a policy row, enable any source/grant or
-- open any runtime path: every default stays disabled/fail-closed.
--
-- Column set is derived from the columns actually read/written by the
-- internal/businessdata PG control plane, executor, catalog loader and cleanup
-- code, plus the review-only admin audit/relation tables from the D0 contract.

-- ---------------------------------------------------------------------------
-- Source registry. credential_ciphertext holds AES-GCM ciphertext produced by
-- the runtime CredentialResolver; no plaintext credential column exists.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS business_data_sources (
    source_id TEXT PRIMARY KEY,
    logical_id VARCHAR(64) NOT NULL UNIQUE,
    enabled BOOLEAN NOT NULL DEFAULT false,
    host VARCHAR(255) NOT NULL,
    port INTEGER NOT NULL CONSTRAINT chk_bd_sources_port CHECK (port BETWEEN 1 AND 65535),
    database_name VARCHAR(64) NOT NULL,
    tls_mode VARCHAR(16) NOT NULL DEFAULT '',
    server_uuid VARCHAR(128) NOT NULL,
    config_version BIGINT NOT NULL CONSTRAINT chk_bd_sources_config_version CHECK (config_version > 0),
    catalog_version BIGINT NOT NULL CONSTRAINT chk_bd_sources_catalog_version CHECK (catalog_version > 0),
    credential_key_id TEXT NOT NULL DEFAULT '',
    credential_version BIGINT NOT NULL DEFAULT 1,
    credential_ciphertext BYTEA,
    tombstone_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT chk_bd_sources_enabled_credential CHECK (
        enabled = false OR (
            credential_ciphertext IS NOT NULL
            AND octet_length(credential_ciphertext) > 0
            AND length(credential_key_id) > 0
            AND credential_version > 0
        )
    )
);

CREATE TABLE IF NOT EXISTS business_data_tables (
    source_id TEXT NOT NULL REFERENCES business_data_sources(source_id) ON DELETE RESTRICT,
    table_id VARCHAR(64) NOT NULL,
    physical_name VARCHAR(64) NOT NULL,
    schema_hash VARCHAR(128) NOT NULL DEFAULT '',
    catalog_version BIGINT NOT NULL,
    query_enabled BOOLEAN NOT NULL DEFAULT false,
    semantics_state TEXT NOT NULL DEFAULT 'verified',
    stable_sort_key JSONB NOT NULL DEFAULT '[]'::jsonb,
    PRIMARY KEY (source_id, table_id)
);

CREATE TABLE IF NOT EXISTS business_data_fields (
    source_id TEXT NOT NULL,
    table_id VARCHAR(64) NOT NULL,
    field_id VARCHAR(64) NOT NULL,
    ordinal INTEGER NOT NULL CONSTRAINT chk_bd_fields_ordinal CHECK (ordinal > 0),
    physical_name VARCHAR(64) NOT NULL,
    mysql_type VARCHAR(32) NOT NULL,
    nullable BOOLEAN NOT NULL DEFAULT false,
    encoding VARCHAR(16) NOT NULL,
    sensitivity TEXT NOT NULL DEFAULT 'normal',
    allowed_ops JSONB NOT NULL DEFAULT '[]'::jsonb,
    semantics_state TEXT NOT NULL DEFAULT 'verified',
    PRIMARY KEY (source_id, table_id, field_id),
    UNIQUE (source_id, table_id, ordinal),
    FOREIGN KEY (source_id, table_id) REFERENCES business_data_tables(source_id, table_id) ON DELETE RESTRICT
);

CREATE TABLE IF NOT EXISTS business_data_relations (
    relation_id VARCHAR(64) NOT NULL,
    source_id TEXT NOT NULL,
    from_table_id VARCHAR(64) NOT NULL,
    to_table_id VARCHAR(64) NOT NULL,
    key_pairs JSONB NOT NULL,
    join_kinds JSONB NOT NULL DEFAULT '[]'::jsonb,
    cardinality VARCHAR(16) NOT NULL DEFAULT 'many_to_one',
    evidence_refs JSONB NOT NULL DEFAULT '[]'::jsonb,
    verified BOOLEAN NOT NULL DEFAULT false,
    enabled BOOLEAN NOT NULL DEFAULT false,
    version BIGINT NOT NULL DEFAULT 1,
    PRIMARY KEY (source_id, relation_id),
    FOREIGN KEY (source_id, from_table_id) REFERENCES business_data_tables(source_id, table_id) ON DELETE RESTRICT,
    FOREIGN KEY (source_id, to_table_id) REFERENCES business_data_tables(source_id, table_id) ON DELETE RESTRICT
);

CREATE TABLE IF NOT EXISTS business_data_row_policies (
    row_policy_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    server_template_enum TEXT NOT NULL,
    mapping_spec JSONB NOT NULL DEFAULT '{}'::jsonb,
    version BIGINT NOT NULL DEFAULT 1,
    enabled BOOLEAN NOT NULL DEFAULT false,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS business_data_grants (
    grant_id UUID PRIMARY KEY,
    source_id TEXT NOT NULL REFERENCES business_data_sources(source_id) ON DELETE RESTRICT,
    user_id VARCHAR(36) NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    table_id VARCHAR(64) NOT NULL,
    actions JSONB NOT NULL DEFAULT '{}'::jsonb,
    row_policy_id UUID REFERENCES business_data_row_policies(row_policy_id) ON DELETE RESTRICT,
    not_before TIMESTAMPTZ,
    expires_at TIMESTAMPTZ,
    revoked_at TIMESTAMPTZ,
    version BIGINT NOT NULL CONSTRAINT chk_bd_grants_version CHECK (version > 0),
    actor VARCHAR(64) NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (source_id, user_id, table_id),
    UNIQUE (grant_id, source_id, table_id),
    FOREIGN KEY (source_id, table_id) REFERENCES business_data_tables(source_id, table_id) ON DELETE RESTRICT
);
CREATE INDEX IF NOT EXISTS idx_bd_grants_active_user_source
    ON business_data_grants(user_id, source_id) WHERE revoked_at IS NULL;

CREATE TABLE IF NOT EXISTS business_data_field_grants (
    grant_id UUID NOT NULL,
    source_id TEXT NOT NULL,
    table_id VARCHAR(64) NOT NULL,
    field_id VARCHAR(64) NOT NULL,
    discover BOOLEAN NOT NULL DEFAULT false,
    schema BOOLEAN NOT NULL DEFAULT false,
    project BOOLEAN NOT NULL DEFAULT false,
    filter BOOLEAN NOT NULL DEFAULT false,
    "order" BOOLEAN NOT NULL DEFAULT false,
    "group" BOOLEAN NOT NULL DEFAULT false,
    "join" BOOLEAN NOT NULL DEFAULT false,
    aggregate_ops JSONB NOT NULL DEFAULT '[]'::jsonb,
    PRIMARY KEY (grant_id, field_id),
    FOREIGN KEY (grant_id, source_id, table_id) REFERENCES business_data_grants(grant_id, source_id, table_id) ON DELETE RESTRICT,
    FOREIGN KEY (source_id, table_id, field_id) REFERENCES business_data_fields(source_id, table_id, field_id) ON DELETE RESTRICT
);

-- The 13 policy columns and defaults/bounds mirror internal/businessdata/config.go.
CREATE TABLE IF NOT EXISTS business_data_policy (
    namespace VARCHAR(64) PRIMARY KEY,
    enabled BOOLEAN NOT NULL DEFAULT false,
    allowed_origins JSONB NOT NULL DEFAULT '[]'::jsonb,
    global_qps INTEGER NOT NULL DEFAULT 3 CONSTRAINT chk_bd_policy_global_qps CHECK (global_qps BETWEEN 1 AND 3),
    max_concurrent_queries INTEGER NOT NULL DEFAULT 3
        CONSTRAINT chk_bd_policy_max_concurrent CHECK (max_concurrent_queries BETWEEN 1 AND 3),
    per_user_max_concurrent_queries INTEGER NOT NULL DEFAULT 1
        CONSTRAINT chk_bd_policy_per_user_max_concurrent CHECK (per_user_max_concurrent_queries BETWEEN 1 AND 1),
    max_result_bytes INTEGER NOT NULL DEFAULT 262144
        CONSTRAINT chk_bd_policy_max_result_bytes CHECK (max_result_bytes BETWEEN 1024 AND 262144),
    max_rows INTEGER NOT NULL DEFAULT 1000 CONSTRAINT chk_bd_policy_max_rows CHECK (max_rows BETWEEN 1 AND 1000),
    query_timeout_seconds INTEGER NOT NULL DEFAULT 5
        CONSTRAINT chk_bd_policy_query_timeout CHECK (query_timeout_seconds BETWEEN 1 AND 5),
    max_open_connections INTEGER NOT NULL DEFAULT 5
        CONSTRAINT chk_bd_policy_max_open CHECK (max_open_connections BETWEEN 1 AND 5),
    max_idle_connections INTEGER NOT NULL DEFAULT 2
        CONSTRAINT chk_bd_policy_max_idle CHECK (max_idle_connections BETWEEN 0 AND 2),
    audit_required BOOLEAN NOT NULL DEFAULT true CONSTRAINT chk_bd_policy_audit_required CHECK (audit_required = true),
    retain_days INTEGER NOT NULL DEFAULT 90 CONSTRAINT chk_bd_policy_retain_days CHECK (retain_days BETWEEN 1 AND 90),
    allow_isolated_access BOOLEAN NOT NULL DEFAULT false,
    version BIGINT NOT NULL DEFAULT 1 CONSTRAINT chk_bd_policy_version CHECK (version > 0),
    actor VARCHAR(64) NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT chk_bd_policy_per_user_le_global CHECK (per_user_max_concurrent_queries <= max_concurrent_queries),
    CONSTRAINT chk_bd_policy_idle_le_open CHECK (max_idle_connections <= max_open_connections),
    CONSTRAINT chk_bd_policy_allowed_origins_array CHECK (jsonb_typeof(allowed_origins) = 'array')
);

CREATE TABLE IF NOT EXISTS business_data_quota_state (
    namespace VARCHAR(64) PRIMARY KEY REFERENCES business_data_policy(namespace) ON DELETE RESTRICT,
    policy_version BIGINT NOT NULL,
    coordination_epoch BIGINT NOT NULL DEFAULT 1,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS business_data_query_starts (
    query_id UUID PRIMARY KEY,
    namespace VARCHAR(64) NOT NULL,
    admitted_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_bd_query_starts_window
    ON business_data_query_starts(namespace, admitted_at);

CREATE TABLE IF NOT EXISTS business_data_query_leases (
    query_id UUID PRIMARY KEY,
    namespace VARCHAR(64) NOT NULL,
    user_id VARCHAR(36) NOT NULL,
    source_id TEXT NOT NULL,
    source_generation BIGINT NOT NULL,
    server_uuid VARCHAR(128) NOT NULL DEFAULT '',
    thread_id BIGINT,
    holder_instance VARCHAR(128) NOT NULL,
    holder_boot VARCHAR(128) NOT NULL,
    attempt_token VARCHAR(128) NOT NULL,
    revision BIGINT NOT NULL DEFAULT 1 CONSTRAINT chk_bd_leases_revision CHECK (revision > 0),
    phase VARCHAR(16) NOT NULL
        CONSTRAINT chk_bd_leases_phase CHECK (phase IN ('executing', 'terminating', 'quarantined', 'terminal')),
    dispatch_state VARCHAR(16) NOT NULL DEFAULT 'not_sent'
        CONSTRAINT chk_bd_leases_dispatch_state CHECK (dispatch_state IN ('not_sent', 'possibly_sent', 'sent', 'unknown')),
    dispatch_intent_at TIMESTAMPTZ,
    sql_started_at TIMESTAMPTZ,
    deadline TIMESTAMPTZ NOT NULL,
    heartbeat_at TIMESTAMPTZ,
    expires_at TIMESTAMPTZ NOT NULL,
    terminal_at TIMESTAMPTZ,
    termination_confirmed_at TIMESTAMPTZ,
    evidence_id TEXT NOT NULL DEFAULT '',
    evidence JSONB,
    quarantined_at TIMESTAMPTZ,
    quarantine_reason TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT chk_bd_leases_terminal_consistent CHECK ((phase = 'terminal') = (terminal_at IS NOT NULL))
);
CREATE INDEX IF NOT EXISTS idx_bd_leases_namespace_phase
    ON business_data_query_leases(namespace, phase);
CREATE INDEX IF NOT EXISTS idx_bd_leases_namespace_user_phase
    ON business_data_query_leases(namespace, user_id, phase);
CREATE INDEX IF NOT EXISTS idx_bd_leases_expires_active
    ON business_data_query_leases(expires_at) WHERE terminal_at IS NULL;

-- Query audit log. status CHECK covers every persisted status produced by the
-- control plane (started/executing/interrupted plus every fixedCodeToAuditStatus
-- mapping and the truncated success status).
CREATE TABLE IF NOT EXISTS business_data_query_logs (
    query_id UUID PRIMARY KEY,
    event_key VARCHAR(255) NOT NULL UNIQUE,
    namespace VARCHAR(64) NOT NULL DEFAULT 'business_data',
    trace_id VARCHAR(255) NOT NULL DEFAULT '',
    user_id VARCHAR(36) NOT NULL,
    api_key_id BIGINT NOT NULL,
    caller_tenant_id BIGINT,
    client_name VARCHAR(128) NOT NULL DEFAULT '',
    client_version VARCHAR(64) NOT NULL DEFAULT '',
    client_source VARCHAR(32) NOT NULL DEFAULT '',
    entry_point VARCHAR(16) NOT NULL CONSTRAINT chk_bd_query_logs_entry_point CHECK (entry_point IN ('external', 'isolated')),
    tool_name VARCHAR(64) NOT NULL,
    source_id TEXT,
    table_ids JSONB NOT NULL DEFAULT '[]'::jsonb,
    request_id_kind VARCHAR(16) NOT NULL DEFAULT 'string',
    schema_version BIGINT NOT NULL DEFAULT 0,
    catalog_version BIGINT NOT NULL DEFAULT 0,
    source_version BIGINT NOT NULL DEFAULT 0,
    grant_version BIGINT NOT NULL DEFAULT 0,
    policy_version BIGINT NOT NULL DEFAULT 0,
    sql_template TEXT NOT NULL DEFAULT '',
    parameters_redacted JSONB NOT NULL DEFAULT '[]'::jsonb,
    query_fingerprint TEXT NOT NULL DEFAULT '',
    status VARCHAR(24) NOT NULL DEFAULT 'started'
        CONSTRAINT chk_bd_query_logs_status CHECK (status IN (
            'started', 'executing', 'denied', 'invalid', 'rate_limited',
            'concurrency_limited', 'coordinator_unavailable', 'succeeded',
            'truncated', 'timed_out', 'canceled', 'source_error',
            'output_error', 'revoked_before_return', 'interrupted'
        )),
    phase VARCHAR(24) NOT NULL DEFAULT 'started',
    rejection_reason VARCHAR(64) NOT NULL DEFAULT '',
    error_code VARCHAR(64) NOT NULL DEFAULT '',
    started_at TIMESTAMPTZ NOT NULL,
    sql_started_at TIMESTAMPTZ,
    ended_at TIMESTAMPTZ,
    heartbeat_at TIMESTAMPTZ,
    duration_ms BIGINT NOT NULL DEFAULT 0 CONSTRAINT chk_bd_query_logs_duration_ms CHECK (duration_ms >= 0),
    mysql_duration_ms BIGINT NOT NULL DEFAULT 0 CONSTRAINT chk_bd_query_logs_mysql_duration_ms CHECK (mysql_duration_ms >= 0),
    returned_rows BIGINT NOT NULL DEFAULT 0 CONSTRAINT chk_bd_query_logs_returned_rows CHECK (returned_rows >= 0),
    observed_rows BIGINT NOT NULL DEFAULT 0 CONSTRAINT chk_bd_query_logs_observed_rows CHECK (observed_rows >= 0),
    result_bytes BIGINT NOT NULL DEFAULT 0 CONSTRAINT chk_bd_query_logs_result_bytes CHECK (result_bytes >= 0),
    truncated BOOLEAN NOT NULL DEFAULT false,
    truncation_reason VARCHAR(32) NOT NULL DEFAULT '',
    delivery_state VARCHAR(16) NOT NULL DEFAULT 'pending'
        CONSTRAINT chk_bd_query_logs_delivery_state CHECK (delivery_state IN ('pending', 'sent', 'transport_failed', 'unknown')),
    holder_instance VARCHAR(128) NOT NULL DEFAULT '',
    holder_boot VARCHAR(128) NOT NULL DEFAULT '',
    attempt_no INTEGER NOT NULL DEFAULT 1,
    terminal_version BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_bd_query_logs_started_at
    ON business_data_query_logs(started_at DESC, query_id);
CREATE INDEX IF NOT EXISTS idx_bd_query_logs_status_started
    ON business_data_query_logs(status, started_at DESC);
CREATE INDEX IF NOT EXISTS idx_bd_query_logs_unended
    ON business_data_query_logs(heartbeat_at) WHERE ended_at IS NULL;

CREATE TABLE IF NOT EXISTS business_data_usage_outbox (
    event_key VARCHAR(255) PRIMARY KEY,
    query_id UUID NOT NULL UNIQUE,
    namespace VARCHAR(64) NOT NULL DEFAULT 'business_data',
    projection JSONB NOT NULL,
    state VARCHAR(16) NOT NULL DEFAULT 'pending'
        CONSTRAINT chk_bd_usage_outbox_state CHECK (state IN ('pending', 'sent', 'conflicting')),
    attempts INTEGER NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_code VARCHAR(64) NOT NULL DEFAULT '',
    delivered_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_bd_outbox_pending_next
    ON business_data_usage_outbox(next_attempt_at) WHERE state = 'pending';

CREATE TABLE IF NOT EXISTS business_data_admin_audits (
    audit_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    operation_id VARCHAR(128) NOT NULL UNIQUE,
    actor VARCHAR(64) NOT NULL,
    action VARCHAR(64) NOT NULL,
    target VARCHAR(255) NOT NULL,
    redacted_before JSONB NOT NULL DEFAULT '{}'::jsonb,
    redacted_after JSONB NOT NULL DEFAULT '{}'::jsonb,
    outcome VARCHAR(16) NOT NULL,
    reason VARCHAR(64) NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    parent_operation_id VARCHAR(128) NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS business_data_cleanup_runs (
    run_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    operation_id VARCHAR(128) NOT NULL UNIQUE,
    fixed_cutoff TIMESTAMPTZ NOT NULL,
    policy_version BIGINT NOT NULL DEFAULT 1,
    cursor_time TIMESTAMPTZ,
    cursor_id VARCHAR(128),
    deleted_logs BIGINT NOT NULL DEFAULT 0,
    state VARCHAR(16) NOT NULL DEFAULT 'running',
    attempts INTEGER NOT NULL DEFAULT 0,
    next_retry_at TIMESTAMPTZ,
    started_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    ended_at TIMESTAMPTZ,
    error_code VARCHAR(64) NOT NULL DEFAULT ''
);

-- ---------------------------------------------------------------------------
-- Immutable identity_only credential category (D0 section C.1). Existing rows
-- are never updated: the NOT NULL DEFAULT false backfills the value virtually.
-- Only scope_type='user_mcp' rows with empty capabilities/knowledge bases,
-- no tenant, fixed scope mode and no full access may be identity_only.
-- ---------------------------------------------------------------------------
ALTER TABLE tenant_api_keys
    ADD COLUMN IF NOT EXISTS identity_only BOOLEAN NOT NULL DEFAULT false;

ALTER TABLE tenant_api_keys
    DROP CONSTRAINT IF EXISTS chk_tenant_api_keys_identity_only;

ALTER TABLE tenant_api_keys
    ADD CONSTRAINT chk_tenant_api_keys_identity_only CHECK (
        identity_only = false OR (
            scope_type = 'user_mcp'
            AND owner_user_id IS NOT NULL
            AND tenant_id IS NULL
            AND full_access = false
            AND personal_scope_mode = 'fixed'
            AND capabilities = '[]'::jsonb
            AND knowledge_base_ids = '[]'::jsonb
        )
    );
