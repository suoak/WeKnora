-- Additive only: no historical metadata, content or publication proof rewrites.
ALTER TABLE knowledges ADD COLUMN IF NOT EXISTS ingestion_record JSON;
ALTER TABLE data_sources ADD COLUMN IF NOT EXISTS owner_user_id VARCHAR(36) NOT NULL DEFAULT '';
ALTER TABLE sync_logs ADD COLUMN IF NOT EXISTS trigger TEXT NOT NULL DEFAULT '';
ALTER TABLE sync_logs ADD COLUMN IF NOT EXISTS initiator_user_id VARCHAR(36) NOT NULL DEFAULT '';
ALTER TABLE sync_logs ADD COLUMN IF NOT EXISTS api_key_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE sync_logs ADD COLUMN IF NOT EXISTS api_key_name TEXT NOT NULL DEFAULT '';
