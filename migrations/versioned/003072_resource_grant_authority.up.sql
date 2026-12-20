-- Resource access grants become capability rows bound to a server-owned issuer.
-- authority_version = 0 marks every pre-existing row: it carries no verifiable
-- issuer, so redemption denies it instead of widening access.
ALTER TABLE resource_access_grants ADD COLUMN IF NOT EXISTS authority_version INTEGER NOT NULL DEFAULT 0;
ALTER TABLE resource_access_grants ADD COLUMN IF NOT EXISTS issuer_principal_type VARCHAR(32) NOT NULL DEFAULT '';
ALTER TABLE resource_access_grants ADD COLUMN IF NOT EXISTS issuer_principal_id VARCHAR(255) NOT NULL DEFAULT '';
ALTER TABLE resource_access_grants ADD COLUMN IF NOT EXISTS issuer_user_id VARCHAR(512) NOT NULL DEFAULT '';
ALTER TABLE resource_access_grants ADD COLUMN IF NOT EXISTS issuer_tenant_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE resource_access_grants ADD COLUMN IF NOT EXISTS credential_key_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE resource_access_grants ADD COLUMN IF NOT EXISTS owner_type VARCHAR(32) NOT NULL DEFAULT '';
ALTER TABLE resource_access_grants ADD COLUMN IF NOT EXISTS owner_id VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE resource_access_grants ADD COLUMN IF NOT EXISTS knowledge_base_id VARCHAR(36) NOT NULL DEFAULT '';
ALTER TABLE resource_access_grants ADD COLUMN IF NOT EXISTS knowledge_id VARCHAR(36) NOT NULL DEFAULT '';
ALTER TABLE resource_access_grants ADD COLUMN IF NOT EXISTS document_version BIGINT NOT NULL DEFAULT 0;
ALTER TABLE resource_access_grants ADD COLUMN IF NOT EXISTS content_hash VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE resource_access_grants ADD COLUMN IF NOT EXISTS operation VARCHAR(32) NOT NULL DEFAULT '';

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
