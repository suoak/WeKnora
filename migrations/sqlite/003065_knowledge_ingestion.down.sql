ALTER TABLE sync_logs DROP COLUMN api_key_name;
ALTER TABLE sync_logs DROP COLUMN api_key_id;
ALTER TABLE sync_logs DROP COLUMN initiator_user_id;
ALTER TABLE sync_logs DROP COLUMN trigger;
ALTER TABLE data_sources DROP COLUMN owner_user_id;
ALTER TABLE knowledges DROP COLUMN ingestion_record;
