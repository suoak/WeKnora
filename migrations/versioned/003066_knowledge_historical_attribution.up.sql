-- Sidecar only: exact publication fingerprints bind every knowledges column.
CREATE TABLE knowledge_historical_attributions (
 tenant_id BIGINT NOT NULL,
 knowledge_id VARCHAR(36) NOT NULL REFERENCES knowledges(id) ON DELETE CASCADE,
 user_id VARCHAR(36) NOT NULL,
 role TEXT NOT NULL CHECK (role='historical_owner'),
 basis TEXT NOT NULL CHECK (basis IN ('kb_creation_audit','kb_creator_record')),
 origin_knowledge_base_id VARCHAR(36) NOT NULL,
 inferred BOOLEAN NOT NULL CHECK (inferred=true),
 batch_id VARCHAR(36) NOT NULL,
 recorded_at TIMESTAMPTZ NOT NULL,
 source_audit_ids JSON NOT NULL DEFAULT '[]',
 PRIMARY KEY (tenant_id,knowledge_id)
);
CREATE INDEX idx_knowledge_historical_attribution_batch ON knowledge_historical_attributions(batch_id);
