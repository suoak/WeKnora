DROP TRIGGER knowledge_asset_binding_update;
DROP TRIGGER knowledge_asset_binding_delete;
CREATE TRIGGER knowledge_asset_binding_insert BEFORE INSERT ON resource_bindings
 WHEN NEW.owner_type='knowledge' AND EXISTS(SELECT 1 FROM knowledge_asset_lifecycles a
 WHERE a.tenant_id=NEW.tenant_id AND a.knowledge_id=NEW.owner_id AND a.state<>'active')
 BEGIN SELECT RAISE(ABORT,'knowledge asset resource relationship is retained'); END;
CREATE TRIGGER knowledge_asset_binding_update BEFORE UPDATE ON resource_bindings
 WHEN OLD.owner_type='knowledge_asset'
 OR (OLD.owner_type='knowledge' AND EXISTS(SELECT 1 FROM knowledge_asset_lifecycles a
 WHERE a.tenant_id=OLD.tenant_id AND a.knowledge_id=OLD.owner_id AND a.state<>'active'))
 OR (NEW.owner_type='knowledge' AND EXISTS(SELECT 1 FROM knowledge_asset_lifecycles a
 WHERE a.tenant_id=NEW.tenant_id AND a.knowledge_id=NEW.owner_id AND a.state<>'active'))
 BEGIN SELECT RAISE(ABORT,'knowledge asset resource relationship is retained'); END;
CREATE TRIGGER knowledge_asset_binding_delete BEFORE DELETE ON resource_bindings
 WHEN OLD.owner_type='knowledge_asset'
 OR (OLD.owner_type='knowledge' AND EXISTS(SELECT 1 FROM knowledge_asset_lifecycles a
 WHERE a.tenant_id=OLD.tenant_id AND a.knowledge_id=OLD.owner_id AND a.state<>'active'))
 BEGIN SELECT RAISE(ABORT,'knowledge asset resource relationship is retained'); END;
