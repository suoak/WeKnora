-- Inactive foundation: no user delete/read route is switched by this DDL.
CREATE TABLE knowledge_asset_lifecycles (
 tenant_id BIGINT NOT NULL,
 knowledge_id VARCHAR(36) NOT NULL,
 state VARCHAR(24) NOT NULL CHECK (state IN ('active','trashed','restoring','archived','revoked','purge_pending','purged')),
 version BIGINT NOT NULL CHECK (version >= 0),
 updated_at TIMESTAMPTZ NOT NULL,
 PRIMARY KEY (tenant_id,knowledge_id)
);
CREATE TABLE knowledge_asset_events (
 tenant_id BIGINT NOT NULL,
 operation_id VARCHAR(64) NOT NULL,
 knowledge_id VARCHAR(36) NOT NULL,
 actor_id VARCHAR(64) NOT NULL,
 request_hash VARCHAR(64) NOT NULL,
 from_state VARCHAR(24) NOT NULL,
 to_state VARCHAR(24) NOT NULL,
 from_version BIGINT NOT NULL CHECK (from_version >= 0),
 to_version BIGINT NOT NULL CHECK (to_version = from_version + 1),
 cause VARCHAR(32) NOT NULL CHECK (cause IN ('USER_TRASH','SOURCE_DELETED','SOURCE_REVOKED','REPARSE_CLEANUP','REVISION_REPLACED','TEMP_RESOURCE_CLEANUP','APPROVED_PURGE')),
 created_at TIMESTAMPTZ NOT NULL,
 PRIMARY KEY (tenant_id,operation_id),
 UNIQUE (tenant_id,knowledge_id,to_version),
 FOREIGN KEY (tenant_id,knowledge_id) REFERENCES knowledge_asset_lifecycles(tenant_id,knowledge_id) ON DELETE RESTRICT
);
CREATE INDEX knowledge_asset_events_actor_time ON knowledge_asset_events(tenant_id,actor_id,created_at);
CREATE INDEX knowledge_asset_lifecycles_state ON knowledge_asset_lifecycles(tenant_id,state,updated_at);
