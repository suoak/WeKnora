-- Rollback for 003075_business_data_governance. Refuses to destroy persisted
-- audit/usage evidence or identity_only credentials: these tables and rows are
-- forward-only once populated (use forward rollback: disable business data,
-- cancel/drain leases, retain audit). The down path is for clean/synthetic
-- databases only.
DO $$ BEGIN
 IF to_regclass('public.business_data_query_logs') IS NOT NULL THEN
  IF EXISTS (SELECT 1 FROM business_data_query_logs) THEN
   RAISE EXCEPTION 'business-data query audit logs exist; use forward rollback';
  END IF;
 END IF;
 IF to_regclass('public.business_data_admin_audits') IS NOT NULL THEN
  IF EXISTS (SELECT 1 FROM business_data_admin_audits) THEN
   RAISE EXCEPTION 'business-data admin audit rows exist; use forward rollback';
  END IF;
 END IF;
 IF to_regclass('public.business_data_query_leases') IS NOT NULL THEN
  IF EXISTS (SELECT 1 FROM business_data_query_leases WHERE terminal_at IS NULL) THEN
   RAISE EXCEPTION 'business-data active leases exist; drain before rollback';
  END IF;
 END IF;
 IF to_regclass('public.business_data_usage_outbox') IS NOT NULL THEN
  IF EXISTS (SELECT 1 FROM business_data_usage_outbox) THEN
   RAISE EXCEPTION 'business-data usage outbox rows exist; use forward rollback';
  END IF;
 END IF;
 IF EXISTS (
  SELECT 1 FROM information_schema.columns
  WHERE table_schema = 'public' AND table_name = 'tenant_api_keys'
    AND column_name = 'identity_only'
 ) THEN
  IF EXISTS (SELECT 1 FROM tenant_api_keys WHERE identity_only = true) THEN
   RAISE EXCEPTION 'identity_only credentials exist; use forward rollback';
  END IF;
 END IF;
END $$;

ALTER TABLE tenant_api_keys DROP CONSTRAINT IF EXISTS chk_tenant_api_keys_identity_only;
ALTER TABLE tenant_api_keys DROP COLUMN IF EXISTS identity_only;

DROP TABLE IF EXISTS business_data_cleanup_runs;
DROP TABLE IF EXISTS business_data_admin_audits;
DROP TABLE IF EXISTS business_data_usage_outbox;
DROP TABLE IF EXISTS business_data_query_logs;
DROP TABLE IF EXISTS business_data_query_leases;
DROP TABLE IF EXISTS business_data_query_starts;
DROP TABLE IF EXISTS business_data_quota_state;
DROP TABLE IF EXISTS business_data_policy;
DROP TABLE IF EXISTS business_data_field_grants;
DROP TABLE IF EXISTS business_data_grants;
DROP TABLE IF EXISTS business_data_row_policies;
DROP TABLE IF EXISTS business_data_relations;
DROP TABLE IF EXISTS business_data_fields;
DROP TABLE IF EXISTS business_data_tables;
DROP TABLE IF EXISTS business_data_sources;
