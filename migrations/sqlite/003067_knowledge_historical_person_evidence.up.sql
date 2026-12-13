CREATE TABLE knowledge_historical_person_evidence (
 tenant_id INTEGER NOT NULL,
 knowledge_id TEXT NOT NULL,
 user_id TEXT NOT NULL,
 origin_knowledge_base_id TEXT NOT NULL,
 name_snapshot TEXT NOT NULL CHECK (trim(name_snapshot)<>''),
 identity_kind TEXT NOT NULL CHECK (identity_kind IN ('user','test_account')),
 audit_snapshot TEXT NOT NULL,
 audit_record_sha256 TEXT NOT NULL,
 recorded_at DATETIME NOT NULL,
 PRIMARY KEY (tenant_id,knowledge_id),
 FOREIGN KEY (tenant_id,knowledge_id)
 REFERENCES knowledge_historical_attributions(tenant_id,knowledge_id) ON DELETE CASCADE
);
