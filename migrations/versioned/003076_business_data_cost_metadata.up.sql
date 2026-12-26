-- PostgreSQL only. No source/grant/policy is enabled and no metadata is inferred.
-- Importers must verify physical metadata, map keys to logical field IDs and
-- bind the entire snapshot to the current catalog version in one transaction.
ALTER TABLE business_data_tables
    ADD COLUMN estimated_rows BIGINT CHECK (estimated_rows >= 0),
    ADD COLUMN estimated_rows_kind VARCHAR(16) NOT NULL DEFAULT '',
    ADD COLUMN primary_key JSONB NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(primary_key) = 'array'),
    ADD COLUMN verified_indexes JSONB NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(verified_indexes) = 'array'),
    ADD COLUMN cost_metadata_version BIGINT NOT NULL DEFAULT 0 CHECK (cost_metadata_version >= 0),
    ADD COLUMN cost_metadata_source_version BIGINT NOT NULL DEFAULT 0 CHECK (cost_metadata_source_version >= 0),
    ADD COLUMN cost_metadata_source VARCHAR(32) NOT NULL DEFAULT '',
    ADD COLUMN cost_metadata_verified_at TIMESTAMPTZ,
    ADD CONSTRAINT chk_bd_cost_metadata_verified CHECK (
        (cost_metadata_version = 0 AND cost_metadata_verified_at IS NULL)
        OR (cost_metadata_version > 0 AND cost_metadata_verified_at IS NOT NULL
            AND cost_metadata_source_version > 0
            AND cost_metadata_source = 'mysql_information_schema')
    ),
    ADD CONSTRAINT chk_bd_estimated_rows_kind CHECK (
        (estimated_rows IS NULL AND estimated_rows_kind = '')
        OR (estimated_rows IS NOT NULL AND estimated_rows_kind = 'approximate')
    );
