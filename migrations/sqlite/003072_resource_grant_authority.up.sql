-- SQLite has no ADD COLUMN IF NOT EXISTS; the migration runner applies this
-- file exactly once. authority_version = 0 marks every pre-existing row.
ALTER TABLE resource_access_grants ADD COLUMN authority_version INTEGER NOT NULL DEFAULT 0;
ALTER TABLE resource_access_grants ADD COLUMN issuer_principal_type VARCHAR(32) NOT NULL DEFAULT '';
ALTER TABLE resource_access_grants ADD COLUMN issuer_principal_id VARCHAR(255) NOT NULL DEFAULT '';
ALTER TABLE resource_access_grants ADD COLUMN issuer_user_id VARCHAR(512) NOT NULL DEFAULT '';
ALTER TABLE resource_access_grants ADD COLUMN issuer_tenant_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE resource_access_grants ADD COLUMN credential_key_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE resource_access_grants ADD COLUMN owner_type VARCHAR(32) NOT NULL DEFAULT '';
ALTER TABLE resource_access_grants ADD COLUMN owner_id VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE resource_access_grants ADD COLUMN knowledge_base_id VARCHAR(36) NOT NULL DEFAULT '';
ALTER TABLE resource_access_grants ADD COLUMN knowledge_id VARCHAR(36) NOT NULL DEFAULT '';
ALTER TABLE resource_access_grants ADD COLUMN document_version BIGINT NOT NULL DEFAULT 0;
ALTER TABLE resource_access_grants ADD COLUMN content_hash VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE resource_access_grants ADD COLUMN operation VARCHAR(32) NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_resource_access_grants_issuer
    ON resource_access_grants (issuer_principal_type, issuer_principal_id, issuer_tenant_id)
    WHERE revoked_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_resource_access_grants_key
    ON resource_access_grants (credential_key_id)
    WHERE revoked_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_resource_access_grants_knowledge
    ON resource_access_grants (knowledge_id)
    WHERE revoked_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_resource_access_grants_owner
    ON resource_access_grants (owner_type, owner_id)
    WHERE revoked_at IS NULL;
