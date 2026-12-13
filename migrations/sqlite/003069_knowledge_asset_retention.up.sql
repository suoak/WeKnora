CREATE TABLE knowledge_trash_records (
 id VARCHAR(36) PRIMARY KEY, tenant_id BIGINT NOT NULL, knowledge_id VARCHAR(36) NOT NULL,
 knowledge_base_id VARCHAR(36) NOT NULL, actor_id VARCHAR(64) NOT NULL,
 operation_id VARCHAR(64) NOT NULL, request_hash VARCHAR(64) NOT NULL,
 reason TEXT NOT NULL DEFAULT '', trashed_at DATETIME NOT NULL, restored_at DATETIME,
 snapshot TEXT NOT NULL, manifest TEXT NOT NULL,
 UNIQUE(tenant_id,operation_id,knowledge_id)
);
CREATE INDEX knowledge_trash_space ON knowledge_trash_records(tenant_id,knowledge_base_id,trashed_at);
CREATE INDEX knowledge_trash_actor ON knowledge_trash_records(tenant_id,actor_id,trashed_at);
CREATE TABLE knowledge_sync_suppressions (
 tenant_id BIGINT NOT NULL, data_source_id VARCHAR(36) NOT NULL, external_id TEXT NOT NULL,
 knowledge_id VARCHAR(36) NOT NULL, trash_record_id VARCHAR(36) NOT NULL,
 created_at DATETIME NOT NULL, released_at DATETIME,
 PRIMARY KEY(tenant_id,data_source_id,external_id)
);
CREATE TABLE knowledge_asset_actor_locks (
 tenant_id BIGINT NOT NULL, actor_id VARCHAR(64) NOT NULL, PRIMARY KEY(tenant_id,actor_id)
);
CREATE TABLE knowledge_asset_wiki_holds (
 tenant_id BIGINT NOT NULL, page_id VARCHAR(36) NOT NULL, trash_record_id VARCHAR(36) NOT NULL,
 knowledge_id VARCHAR(36) NOT NULL, page_version INTEGER NOT NULL,
 created_at DATETIME NOT NULL, resolved_at DATETIME,
 PRIMARY KEY(tenant_id,page_id,trash_record_id)
);
CREATE TABLE knowledge_asset_policies (
 tenant_id BIGINT NOT NULL, knowledge_base_id VARCHAR(36) NOT NULL,
 settings TEXT NOT NULL, core_protected BOOLEAN NOT NULL DEFAULT FALSE,
 version BIGINT NOT NULL DEFAULT 1 CHECK(version>0), PRIMARY KEY(tenant_id,knowledge_base_id)
);
CREATE TRIGGER knowledge_asset_row_update BEFORE UPDATE ON knowledges
 WHEN EXISTS(SELECT 1 FROM knowledge_asset_lifecycles a WHERE a.tenant_id=OLD.tenant_id AND a.knowledge_id=OLD.id
 AND (a.state<>'active' OR NEW.id IS NOT OLD.id OR NEW.tenant_id IS NOT OLD.tenant_id
 OR (OLD.deleted_at IS NULL AND NEW.deleted_at IS NOT NULL
 AND NOT EXISTS(SELECT 1 FROM knowledge_trash_records tr WHERE tr.tenant_id=OLD.tenant_id
 AND tr.knowledge_id=OLD.id AND tr.restored_at IS NULL AND tr.trashed_at=NEW.deleted_at))))
 BEGIN SELECT RAISE(ABORT,'knowledge asset is retained'); END;

CREATE TRIGGER knowledge_asset_row_delete BEFORE DELETE ON knowledges
 WHEN EXISTS(SELECT 1 FROM knowledge_asset_lifecycles a WHERE a.tenant_id=OLD.tenant_id AND a.knowledge_id=OLD.id) BEGIN SELECT RAISE(ABORT,'knowledge asset is retained'); END;

CREATE TRIGGER knowledge_asset_chunk_insert BEFORE INSERT ON chunks
 WHEN EXISTS(SELECT 1 FROM knowledge_asset_lifecycles a WHERE a.tenant_id=NEW.tenant_id AND a.knowledge_id=NEW.knowledge_id AND a.state<>'active') BEGIN SELECT RAISE(ABORT,'knowledge asset is retained'); END;

CREATE TRIGGER knowledge_asset_chunk_update BEFORE UPDATE ON chunks
 WHEN EXISTS(SELECT 1 FROM knowledge_asset_lifecycles a WHERE a.tenant_id=NEW.tenant_id AND a.knowledge_id=NEW.knowledge_id AND a.state<>'active') OR EXISTS(SELECT 1 FROM knowledge_asset_lifecycles a WHERE a.tenant_id=OLD.tenant_id AND a.knowledge_id=OLD.knowledge_id AND a.state<>'active') BEGIN SELECT RAISE(ABORT,'knowledge asset is retained'); END;

CREATE TRIGGER knowledge_asset_chunk_delete BEFORE DELETE ON chunks
 WHEN EXISTS(SELECT 1 FROM knowledge_asset_lifecycles a WHERE a.tenant_id=OLD.tenant_id AND a.knowledge_id=OLD.knowledge_id AND a.state<>'active') BEGIN SELECT RAISE(ABORT,'knowledge asset is retained'); END;

CREATE TRIGGER knowledge_asset_resource_delete BEFORE DELETE ON resources
 WHEN EXISTS(SELECT 1 FROM resource_bindings b WHERE b.resource_id=OLD.id AND b.owner_type='knowledge_asset') BEGIN SELECT RAISE(ABORT,'knowledge asset is retained'); END;

CREATE TRIGGER knowledge_asset_resource_update BEFORE UPDATE ON resources
 WHEN (NEW.deleted_at IS NOT NULL OR NEW.state<>'active' OR NEW.lifecycle<>'persistent' OR NEW.expires_at IS NOT NULL
 OR NEW.id IS NOT OLD.id OR NEW.tenant_id IS NOT OLD.tenant_id OR NEW.handle IS NOT OLD.handle
 OR NEW.storage_backend_id IS NOT OLD.storage_backend_id OR NEW.provider IS NOT OLD.provider
 OR NEW.physical_path IS NOT OLD.physical_path OR NEW.location_hash IS NOT OLD.location_hash
 OR NEW.content_hash IS NOT OLD.content_hash OR NEW.size IS NOT OLD.size)
 AND EXISTS(SELECT 1 FROM resource_bindings b WHERE b.resource_id=OLD.id AND b.owner_type='knowledge_asset')
 BEGIN SELECT RAISE(ABORT,'knowledge asset is retained'); END;

CREATE TRIGGER knowledge_asset_binding_update BEFORE UPDATE ON resource_bindings
 WHEN OLD.owner_type='knowledge_asset' BEGIN SELECT RAISE(ABORT,'knowledge asset is retained'); END;

CREATE TRIGGER knowledge_asset_binding_delete BEFORE DELETE ON resource_bindings
 WHEN OLD.owner_type='knowledge_asset' BEGIN SELECT RAISE(ABORT,'knowledge asset is retained'); END;

CREATE TRIGGER knowledge_asset_source_insert BEFORE INSERT ON knowledges
 WHEN EXISTS(SELECT 1 FROM knowledge_sync_suppressions s WHERE s.tenant_id=NEW.tenant_id
 AND s.data_source_id=json_extract(NEW.metadata,'$.datasource_id')
 AND s.external_id=COALESCE(NULLIF(json_extract(NEW.metadata,'$.sink_external_id'),''),
 json_extract(NEW.metadata,'$.external_id')) AND s.released_at IS NULL)
 BEGIN SELECT RAISE(ABORT,'source identity is suppressed by asset trash'); END;
CREATE TRIGGER knowledge_asset_source_update BEFORE UPDATE OF metadata ON knowledges
 WHEN EXISTS(SELECT 1 FROM knowledge_sync_suppressions s WHERE s.tenant_id=NEW.tenant_id
 AND s.data_source_id=json_extract(NEW.metadata,'$.datasource_id')
 AND s.external_id=COALESCE(NULLIF(json_extract(NEW.metadata,'$.sink_external_id'),''),
 json_extract(NEW.metadata,'$.external_id')) AND s.released_at IS NULL)
 BEGIN SELECT RAISE(ABORT,'source identity is suppressed by asset trash'); END;
