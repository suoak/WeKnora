-- SYNTHETIC FIXTURE ONLY. Never applied automatically by the adapter.
CREATE TABLE rv_documents (
 tenant_id BIGINT NOT NULL, kb_id TEXT NOT NULL, knowledge_id TEXT NOT NULL,
 kind TEXT NOT NULL, personal_managed INTEGER NOT NULL,
 active_version TEXT NOT NULL, current_version TEXT NOT NULL, pending_task TEXT NOT NULL,
 revision BIGINT NOT NULL, generation BIGINT NOT NULL, access_epoch BIGINT NOT NULL,
 read_allowed INTEGER NOT NULL, write_allowed INTEGER NOT NULL,
 PRIMARY KEY (tenant_id,kb_id,knowledge_id)
);
CREATE TABLE rv_versions (
 tenant_id BIGINT NOT NULL, kb_id TEXT NOT NULL, knowledge_id TEXT NOT NULL,
 version_id TEXT NOT NULL, digest TEXT NOT NULL, payload TEXT NOT NULL, published INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY (tenant_id,kb_id,knowledge_id,version_id), UNIQUE (version_id)
);
CREATE TABLE rv_attempts (
 tenant_id BIGINT NOT NULL, kb_id TEXT NOT NULL, knowledge_id TEXT NOT NULL,
 version_id TEXT NOT NULL, task_id TEXT NOT NULL, token_json TEXT NOT NULL,
 base_revision BIGINT NOT NULL, state TEXT NOT NULL, external_receipt TEXT NOT NULL,
 PRIMARY KEY (tenant_id,kb_id,knowledge_id,version_id),
 UNIQUE (tenant_id,kb_id,knowledge_id,task_id)
);
CREATE TABLE rv_output_ids (
 tenant_id BIGINT NOT NULL, kb_id TEXT NOT NULL, knowledge_id TEXT NOT NULL,
 output_id TEXT NOT NULL, version_id TEXT NOT NULL,
 PRIMARY KEY (tenant_id,kb_id,knowledge_id,output_id),
 FOREIGN KEY (tenant_id,kb_id,knowledge_id,version_id)
 REFERENCES rv_versions(tenant_id,kb_id,knowledge_id,version_id)
);
CREATE TABLE rv_publications (
 tenant_id BIGINT NOT NULL, kb_id TEXT NOT NULL, knowledge_id TEXT NOT NULL,
 task_id TEXT NOT NULL, token_json TEXT NOT NULL,
 PRIMARY KEY (tenant_id,kb_id,knowledge_id,task_id)
);
CREATE TABLE rv_resolutions (
 tenant_id BIGINT NOT NULL, kb_id TEXT NOT NULL, knowledge_id TEXT NOT NULL,
 task_id TEXT NOT NULL, record_json TEXT NOT NULL,
 PRIMARY KEY (tenant_id,kb_id,knowledge_id,task_id)
);
CREATE TABLE rv_retention (
 tenant_id BIGINT NOT NULL, kb_id TEXT NOT NULL, knowledge_id TEXT NOT NULL,
 version_id TEXT NOT NULL, expires_at BIGINT NOT NULL,
 PRIMARY KEY (tenant_id,kb_id,knowledge_id,version_id),
 FOREIGN KEY (tenant_id,kb_id,knowledge_id,version_id)
 REFERENCES rv_versions(tenant_id,kb_id,knowledge_id,version_id)
);
