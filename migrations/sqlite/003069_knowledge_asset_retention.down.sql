CREATE TEMP TABLE IF NOT EXISTS knowledge_retention_rollback_guard(safe INTEGER CHECK(safe=1));
DELETE FROM knowledge_retention_rollback_guard;
INSERT INTO knowledge_retention_rollback_guard(safe) SELECT CASE WHEN
 EXISTS(SELECT 1 FROM knowledge_trash_records) OR EXISTS(SELECT 1 FROM knowledge_sync_suppressions)
 OR EXISTS(SELECT 1 FROM knowledge_asset_lifecycles) OR EXISTS(SELECT 1 FROM knowledge_asset_wiki_holds) THEN 0 ELSE 1 END;
DROP TRIGGER knowledge_asset_row_update;
DROP TRIGGER knowledge_asset_row_delete;
DROP TRIGGER knowledge_asset_chunk_insert;
DROP TRIGGER knowledge_asset_chunk_update;
DROP TRIGGER knowledge_asset_chunk_delete;
DROP TRIGGER knowledge_asset_resource_delete;
DROP TRIGGER knowledge_asset_resource_update;
DROP TRIGGER knowledge_asset_binding_update;
DROP TRIGGER knowledge_asset_binding_delete;
DROP TRIGGER knowledge_asset_source_insert;
DROP TRIGGER knowledge_asset_source_update;
DROP TABLE knowledge_asset_policies;
DROP TABLE knowledge_asset_wiki_holds;
DROP TABLE knowledge_asset_actor_locks;
DROP TABLE knowledge_sync_suppressions;
DROP TABLE knowledge_trash_records;
DROP TABLE knowledge_retention_rollback_guard;
