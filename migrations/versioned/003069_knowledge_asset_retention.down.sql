DO $$ BEGIN
 IF EXISTS(SELECT 1 FROM knowledge_trash_records) OR EXISTS(SELECT 1 FROM knowledge_sync_suppressions)
  OR EXISTS(SELECT 1 FROM knowledge_asset_lifecycles) OR EXISTS(SELECT 1 FROM knowledge_asset_wiki_holds) THEN
  RAISE EXCEPTION 'retained assets exist; use forward rollback';
 END IF;
END $$;
DROP TRIGGER knowledge_asset_binding_guard ON resource_bindings;
DROP TRIGGER knowledge_asset_source_guard ON knowledges;
DROP FUNCTION protect_knowledge_asset_source();
DROP FUNCTION protect_knowledge_asset_binding();
DROP TRIGGER knowledge_asset_resource_guard ON resources;
DROP FUNCTION protect_knowledge_asset_resource();
DROP TRIGGER knowledge_asset_chunk_guard ON chunks;
DROP FUNCTION protect_knowledge_asset_chunk();
DROP TRIGGER knowledge_asset_row_guard ON knowledges;
DROP FUNCTION protect_knowledge_asset_row();
DROP TABLE knowledge_asset_policies;
DROP TABLE knowledge_asset_wiki_holds;
DROP TABLE knowledge_asset_actor_locks;
DROP TABLE knowledge_sync_suppressions;
DROP TABLE knowledge_trash_records;
