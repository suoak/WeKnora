-- Separate evidence: preserve every original attribution/knowledge column and hash.
CREATE TABLE knowledge_historical_person_evidence (
 tenant_id BIGINT NOT NULL,
 knowledge_id VARCHAR(36) NOT NULL,
 user_id VARCHAR(36) NOT NULL,
 origin_knowledge_base_id VARCHAR(36) NOT NULL,
 name_snapshot TEXT NOT NULL CHECK (trim(name_snapshot)<>''),
 identity_kind TEXT NOT NULL CHECK (identity_kind IN ('user','test_account')),
 audit_snapshot JSON NOT NULL,
 audit_record_sha256 VARCHAR(64) NOT NULL,
 recorded_at TIMESTAMPTZ NOT NULL,
 PRIMARY KEY (tenant_id,knowledge_id),
 FOREIGN KEY (tenant_id,knowledge_id)
 REFERENCES knowledge_historical_attributions(tenant_id,knowledge_id) ON DELETE CASCADE
);
