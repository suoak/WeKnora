CREATE TABLE knowledge_historical_attributions (
 tenant_id INTEGER NOT NULL,
 knowledge_id TEXT NOT NULL REFERENCES knowledges(id) ON DELETE CASCADE,
 user_id TEXT NOT NULL,
 role TEXT NOT NULL CHECK (role='historical_owner'),
 basis TEXT NOT NULL CHECK (basis IN ('kb_creation_audit','kb_creator_record')),
 origin_knowledge_base_id TEXT NOT NULL,
 inferred BOOLEAN NOT NULL CHECK (inferred=1),
 batch_id TEXT NOT NULL,
 recorded_at DATETIME NOT NULL,
 source_audit_ids TEXT NOT NULL DEFAULT '[]',
 PRIMARY KEY (tenant_id,knowledge_id)
);
CREATE INDEX idx_knowledge_historical_attribution_batch ON knowledge_historical_attributions(batch_id);
