-- Export provenance before running: rollback drops only the new attribution.
ALTER TABLE sync_logs DROP COLUMN IF EXISTS api_key_name;
ALTER TABLE sync_logs DROP COLUMN IF EXISTS api_key_id;
ALTER TABLE sync_logs DROP COLUMN IF EXISTS initiator_user_id;
ALTER TABLE sync_logs DROP COLUMN IF EXISTS trigger;
ALTER TABLE data_sources DROP COLUMN IF EXISTS owner_user_id;
ALTER TABLE knowledges DROP COLUMN IF EXISTS ingestion_record;
