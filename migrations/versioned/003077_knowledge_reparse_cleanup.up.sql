-- Additive only. This table is internal evidence, not a queue to be replayed.
CREATE TABLE IF NOT EXISTS knowledge_reparse_cleanups (
    id varchar(64) PRIMARY KEY,
    owner varchar(36) NOT NULL,
    actor_id varchar(36) NOT NULL,
    tenant_id bigint NOT NULL,
    knowledge_id varchar(36) NOT NULL,
    knowledge_base_id varchar(36) NOT NULL,
    attempt integer NOT NULL CHECK (attempt > 0),
    snapshot varchar(64) NOT NULL,
    request_key varchar(64) NOT NULL,
    fingerprint varchar(64) NOT NULL,
    lifecycle_version bigint NOT NULL DEFAULT 0 CHECK (lifecycle_version >= 0),
    original_knowledge jsonb NOT NULL,
    target_attempt integer NOT NULL DEFAULT 0,
    target_root varchar(64) NOT NULL DEFAULT '',
    task_id varchar(128) NOT NULL DEFAULT '',
    task_queue varchar(64) NOT NULL DEFAULT '',
    task_payload bytea,
    dispatch_state varchar(16) NOT NULL DEFAULT 'not_ready' CHECK (dispatch_state IN ('not_ready','ready','sending','unknown','queued','received')),
    execution_state varchar(16) NOT NULL DEFAULT 'unclaimed' CHECK (execution_state IN ('unclaimed','claimed','parent_done','review')),
    execution_owner varchar(36) NOT NULL DEFAULT '',
    source_proof varchar(64) NOT NULL,
    storage_size bigint NOT NULL CHECK (storage_size >= 0),
    original_ops jsonb NOT NULL,
    state varchar(32) NOT NULL CHECK (state IN ('prepared','external_started','external_done','review','accounted')),
    created_at timestamptz,
    updated_at timestamptz,
    UNIQUE (tenant_id, knowledge_id, attempt),
    UNIQUE (tenant_id, knowledge_id, request_key)
);


-- down intentionally preserves evidence. Re-up accepts only the same contract;
-- a table with a convenient name is not sufficient proof of compatibility.
DO $contract$
DECLARE actual_columns jsonb; expected_columns jsonb;
        actual_constraints text[]; expected_constraints text[];
        actual_indexes jsonb; expected_indexes jsonb;
BEGIN
    CREATE TEMP TABLE _knowhub_reparse_contract (
        id varchar(64) PRIMARY KEY,
        owner varchar(36) NOT NULL,
    actor_id varchar(36) NOT NULL,
        tenant_id bigint NOT NULL,
        knowledge_id varchar(36) NOT NULL,
        knowledge_base_id varchar(36) NOT NULL,
        attempt integer NOT NULL CHECK (attempt > 0),
        snapshot varchar(64) NOT NULL,
    request_key varchar(64) NOT NULL,
    fingerprint varchar(64) NOT NULL,
    lifecycle_version bigint NOT NULL DEFAULT 0 CHECK (lifecycle_version >= 0),
    original_knowledge jsonb NOT NULL,
    target_attempt integer NOT NULL DEFAULT 0,
    target_root varchar(64) NOT NULL DEFAULT '',
    task_id varchar(128) NOT NULL DEFAULT '',
    task_queue varchar(64) NOT NULL DEFAULT '',
    task_payload bytea,
    dispatch_state varchar(16) NOT NULL DEFAULT 'not_ready' CHECK (dispatch_state IN ('not_ready','ready','sending','unknown','queued','received')),
    execution_state varchar(16) NOT NULL DEFAULT 'unclaimed' CHECK (execution_state IN ('unclaimed','claimed','parent_done','review')),
    execution_owner varchar(36) NOT NULL DEFAULT '',
        source_proof varchar(64) NOT NULL,
        storage_size bigint NOT NULL CHECK (storage_size >= 0),
        original_ops jsonb NOT NULL,
        state varchar(32) NOT NULL CHECK (state IN ('prepared','external_started','external_done','review','accounted')),
        created_at timestamptz,
        updated_at timestamptz,
        UNIQUE (tenant_id, knowledge_id, attempt),
    UNIQUE (tenant_id, knowledge_id, request_key)
    ) ON COMMIT DROP;
    SELECT jsonb_agg(jsonb_build_array(attname,format_type(atttypid,atttypmod),attnotnull,attidentity,attgenerated,attcollation,(SELECT pg_get_expr(adbin,adrelid) FROM pg_attrdef WHERE adrelid=attrelid AND adnum=attnum)) ORDER BY attnum)
        INTO actual_columns FROM pg_attribute WHERE attrelid='knowledge_reparse_cleanups'::regclass AND attnum>0 AND NOT attisdropped;
    SELECT jsonb_agg(jsonb_build_array(attname,format_type(atttypid,atttypmod),attnotnull,attidentity,attgenerated,attcollation,(SELECT pg_get_expr(adbin,adrelid) FROM pg_attrdef WHERE adrelid=attrelid AND adnum=attnum)) ORDER BY attnum)
        INTO expected_columns FROM pg_attribute WHERE attrelid='_knowhub_reparse_contract'::regclass AND attnum>0 AND NOT attisdropped;
    SELECT array_agg(pg_get_constraintdef(oid) ORDER BY pg_get_constraintdef(oid)) INTO actual_constraints
        FROM pg_constraint WHERE conrelid='knowledge_reparse_cleanups'::regclass;
    SELECT array_agg(pg_get_constraintdef(oid) ORDER BY pg_get_constraintdef(oid)) INTO expected_constraints
        FROM pg_constraint WHERE conrelid='_knowhub_reparse_contract'::regclass;
    IF actual_columns IS DISTINCT FROM expected_columns OR actual_constraints IS DISTINCT FROM expected_constraints THEN
        RAISE EXCEPTION 'reparse cleanup schema contract mismatch';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid='knowledge_reparse_cleanups'::regclass AND NOT tgisinternal)
       OR EXISTS (SELECT 1 FROM pg_class WHERE oid='knowledge_reparse_cleanups'::regclass AND (relrowsecurity OR relforcerowsecurity)) THEN
        RAISE EXCEPTION 'reparse cleanup unexpected trigger or row security';
    END IF;
    CREATE INDEX IF NOT EXISTS knowledge_reparse_cleanup_pending ON knowledge_reparse_cleanups (tenant_id, knowledge_id, state);
    CREATE INDEX _knowhub_reparse_expected_pending ON _knowhub_reparse_contract (tenant_id, knowledge_id, state);
    SELECT jsonb_agg(contract ORDER BY contract::text) INTO actual_indexes FROM (
        SELECT jsonb_build_array(am.amname,i.indisunique,i.indisprimary,i.indisexclusion,i.indisvalid,i.indisready,
            i.indimmediate,i.indnullsnotdistinct,i.indnatts,i.indnkeyatts,i.indkey::text,i.indclass::text,
            i.indcollation::text,i.indoption::text,pg_get_expr(i.indexprs,i.indrelid),pg_get_expr(i.indpred,i.indrelid)) AS contract
        FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid JOIN pg_am am ON am.oid=c.relam
        WHERE i.indrelid='knowledge_reparse_cleanups'::regclass
    ) contracts;
    SELECT jsonb_agg(contract ORDER BY contract::text) INTO expected_indexes FROM (
        SELECT jsonb_build_array(am.amname,i.indisunique,i.indisprimary,i.indisexclusion,i.indisvalid,i.indisready,
            i.indimmediate,i.indnullsnotdistinct,i.indnatts,i.indnkeyatts,i.indkey::text,i.indclass::text,
            i.indcollation::text,i.indoption::text,pg_get_expr(i.indexprs,i.indrelid),pg_get_expr(i.indpred,i.indrelid)) AS contract
        FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid JOIN pg_am am ON am.oid=c.relam
        WHERE i.indrelid='_knowhub_reparse_contract'::regclass
    ) contracts;
    IF actual_indexes IS DISTINCT FROM expected_indexes THEN
        RAISE EXCEPTION 'reparse cleanup index contract mismatch';
    END IF;
    DROP TABLE _knowhub_reparse_contract;
END
$contract$;
