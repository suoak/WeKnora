-- Dropping the authority columns would silently convert bound capability rows
-- back into unbound legacy tokens. Refuse while any bound row exists; the
-- operator must let those grants expire (or revoke them) before rolling back.
DO $$ BEGIN
 IF EXISTS(SELECT 1 FROM resource_access_grants WHERE authority_version > 0) THEN
  RAISE EXCEPTION 'bound resource grants exist; revoke or expire them before rollback';
 END IF;
END $$;
DROP INDEX IF EXISTS idx_resource_access_grants_owner;
DROP INDEX IF EXISTS idx_resource_access_grants_knowledge;
DROP INDEX IF EXISTS idx_resource_access_grants_key;
DROP INDEX IF EXISTS idx_resource_access_grants_issuer;
ALTER TABLE resource_access_grants DROP COLUMN IF EXISTS operation;
ALTER TABLE resource_access_grants DROP COLUMN IF EXISTS content_hash;
ALTER TABLE resource_access_grants DROP COLUMN IF EXISTS document_version;
ALTER TABLE resource_access_grants DROP COLUMN IF EXISTS knowledge_id;
ALTER TABLE resource_access_grants DROP COLUMN IF EXISTS knowledge_base_id;
ALTER TABLE resource_access_grants DROP COLUMN IF EXISTS owner_id;
ALTER TABLE resource_access_grants DROP COLUMN IF EXISTS owner_type;
ALTER TABLE resource_access_grants DROP COLUMN IF EXISTS credential_key_id;
ALTER TABLE resource_access_grants DROP COLUMN IF EXISTS issuer_tenant_id;
ALTER TABLE resource_access_grants DROP COLUMN IF EXISTS issuer_user_id;
ALTER TABLE resource_access_grants DROP COLUMN IF EXISTS issuer_principal_id;
ALTER TABLE resource_access_grants DROP COLUMN IF EXISTS issuer_principal_type;
ALTER TABLE resource_access_grants DROP COLUMN IF EXISTS authority_version;
