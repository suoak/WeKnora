-- Serialize resource relationship changes with lifecycle enrollment. Preserving
-- only the retention binding leaves original attachment relationships mutable.
CREATE OR REPLACE FUNCTION protect_knowledge_asset_binding() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE old_owner TEXT; new_owner TEXT; old_tenant BIGINT; new_tenant BIGINT;
BEGIN
 IF TG_OP<>'INSERT' THEN
  IF OLD.owner_type='knowledge_asset' THEN RAISE EXCEPTION 'knowledge asset retention cannot be released'; END IF;
  IF OLD.owner_type='knowledge' THEN old_owner:=OLD.owner_id; old_tenant:=OLD.tenant_id; END IF;
 END IF;
 IF TG_OP<>'DELETE' THEN
  IF NEW.owner_type='knowledge' THEN new_owner:=NEW.owner_id; new_tenant:=NEW.tenant_id; END IF;
 END IF;
 -- The same row lock is acquired by Trash before inspecting the full manifest.
 PERFORM 1 FROM knowledges k
  WHERE (k.id=old_owner AND k.tenant_id=old_tenant) OR (k.id=new_owner AND k.tenant_id=new_tenant)
  ORDER BY k.tenant_id,k.id FOR UPDATE;
 IF EXISTS(SELECT 1 FROM knowledge_asset_lifecycles a WHERE a.state<>'active'
  AND ((a.knowledge_id=old_owner AND a.tenant_id=old_tenant)
    OR (a.knowledge_id=new_owner AND a.tenant_id=new_tenant))) THEN
  RAISE EXCEPTION 'knowledge asset resource relationship is retained';
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF;
 RETURN NEW;
END $$;
DROP TRIGGER knowledge_asset_binding_guard ON resource_bindings;
CREATE TRIGGER knowledge_asset_binding_guard BEFORE INSERT OR UPDATE OR DELETE ON resource_bindings
 FOR EACH ROW EXECUTE FUNCTION protect_knowledge_asset_binding();
