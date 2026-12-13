DO $$ BEGIN
 IF EXISTS(SELECT 1 FROM knowledge_asset_lifecycles) THEN
  RAISE EXCEPTION 'retained assets exist; use forward rollback';
 END IF;
END $$;
DROP TRIGGER knowledge_asset_binding_guard ON resource_bindings;
CREATE OR REPLACE FUNCTION protect_knowledge_asset_binding() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF OLD.owner_type='knowledge_asset' THEN RAISE EXCEPTION 'knowledge asset retention cannot be released'; END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER knowledge_asset_binding_guard BEFORE UPDATE OR DELETE ON resource_bindings
 FOR EACH ROW EXECUTE FUNCTION protect_knowledge_asset_binding();
