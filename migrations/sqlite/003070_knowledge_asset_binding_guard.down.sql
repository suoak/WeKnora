CREATE TEMP TABLE IF NOT EXISTS knowledge_binding_rollback_guard(safe INTEGER CHECK(safe=1));
DELETE FROM knowledge_binding_rollback_guard;
INSERT INTO knowledge_binding_rollback_guard(safe)
 SELECT CASE WHEN EXISTS(SELECT 1 FROM knowledge_asset_lifecycles) THEN 0 ELSE 1 END;
DROP TRIGGER knowledge_asset_binding_insert;
DROP TRIGGER knowledge_asset_binding_update;
DROP TRIGGER knowledge_asset_binding_delete;
CREATE TRIGGER knowledge_asset_binding_update BEFORE UPDATE ON resource_bindings
 WHEN OLD.owner_type='knowledge_asset' BEGIN SELECT RAISE(ABORT,'knowledge asset is retained'); END;
CREATE TRIGGER knowledge_asset_binding_delete BEFORE DELETE ON resource_bindings
 WHEN OLD.owner_type='knowledge_asset' BEGIN SELECT RAISE(ABORT,'knowledge asset is retained'); END;
DROP TABLE knowledge_binding_rollback_guard;
