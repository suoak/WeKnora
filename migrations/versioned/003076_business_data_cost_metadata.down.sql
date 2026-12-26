-- Disable the module and sources, then drain every lease before rollback.
-- Audit/outbox/credentials are preserved. Re-upgrade leaves metadata unknown;
-- a new verified import is required, never a guessed permissive fallback.
DO $$ BEGIN
 LOCK TABLE business_data_sources, business_data_policy, business_data_query_leases IN SHARE MODE;
 IF EXISTS (SELECT 1 FROM business_data_sources WHERE enabled)
    OR EXISTS (SELECT 1 FROM business_data_policy WHERE enabled) THEN
  RAISE EXCEPTION 'disable business data before cost metadata rollback';
 END IF;
 IF EXISTS (SELECT 1 FROM business_data_query_leases WHERE terminal_at IS NULL) THEN
  RAISE EXCEPTION 'drain business-data leases before cost metadata rollback';
 END IF;
 ALTER TABLE business_data_tables
    DROP CONSTRAINT chk_bd_cost_metadata_verified,
    DROP CONSTRAINT chk_bd_estimated_rows_kind,
    DROP COLUMN cost_metadata_verified_at,
    DROP COLUMN cost_metadata_version,
    DROP COLUMN cost_metadata_source_version,
    DROP COLUMN cost_metadata_source,
    DROP COLUMN verified_indexes,
    DROP COLUMN primary_key,
    DROP COLUMN estimated_rows_kind,
    DROP COLUMN estimated_rows;
END $$;
