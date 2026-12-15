CREATE TABLE knowledge_trash_records (
 id VARCHAR(36) PRIMARY KEY, tenant_id BIGINT NOT NULL, knowledge_id VARCHAR(36) NOT NULL,
 knowledge_base_id VARCHAR(36) NOT NULL, actor_id VARCHAR(64) NOT NULL,
 operation_id VARCHAR(64) NOT NULL, request_hash VARCHAR(64) NOT NULL,
 reason TEXT NOT NULL DEFAULT '', trashed_at TIMESTAMPTZ NOT NULL, restored_at TIMESTAMPTZ,
 snapshot TEXT NOT NULL, manifest TEXT NOT NULL,
 UNIQUE(tenant_id,operation_id,knowledge_id)
);
CREATE INDEX knowledge_trash_space ON knowledge_trash_records(tenant_id,knowledge_base_id,trashed_at);
CREATE INDEX knowledge_trash_actor ON knowledge_trash_records(tenant_id,actor_id,trashed_at);
CREATE TABLE knowledge_sync_suppressions (
 tenant_id BIGINT NOT NULL, data_source_id VARCHAR(36) NOT NULL, external_id TEXT NOT NULL,
 knowledge_id VARCHAR(36) NOT NULL, trash_record_id VARCHAR(36) NOT NULL,
 created_at TIMESTAMPTZ NOT NULL, released_at TIMESTAMPTZ,
 PRIMARY KEY(tenant_id,data_source_id,external_id)
);
CREATE TABLE knowledge_asset_actor_locks (
 tenant_id BIGINT NOT NULL, actor_id VARCHAR(64) NOT NULL, PRIMARY KEY(tenant_id,actor_id)
);
CREATE TABLE knowledge_asset_wiki_holds (
 tenant_id BIGINT NOT NULL, page_id VARCHAR(36) NOT NULL, trash_record_id VARCHAR(36) NOT NULL,
 knowledge_id VARCHAR(36) NOT NULL, page_version INTEGER NOT NULL,
 created_at TIMESTAMPTZ NOT NULL, resolved_at TIMESTAMPTZ,
 PRIMARY KEY(tenant_id,page_id,trash_record_id)
);
CREATE TABLE knowledge_asset_policies (
 tenant_id BIGINT NOT NULL, knowledge_base_id VARCHAR(36) NOT NULL,
 settings TEXT NOT NULL, core_protected BOOLEAN NOT NULL DEFAULT FALSE,
 version BIGINT NOT NULL DEFAULT 1 CHECK(version>0), PRIMARY KEY(tenant_id,knowledge_base_id)
);
CREATE FUNCTION protect_knowledge_asset_row() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='DELETE' THEN
  IF EXISTS(SELECT 1 FROM knowledge_asset_lifecycles a WHERE a.tenant_id=OLD.tenant_id AND a.knowledge_id=OLD.id) THEN
   RAISE EXCEPTION 'knowledge asset is retained';
  END IF;
  RETURN OLD;
 END IF;
 IF EXISTS (SELECT 1 FROM knowledge_asset_lifecycles a WHERE a.tenant_id=OLD.tenant_id AND a.knowledge_id=OLD.id
  AND (a.state<>'active'
   OR NEW.id IS DISTINCT FROM OLD.id OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id)) THEN
  RAISE EXCEPTION 'knowledge asset is retained';
 END IF;
 IF TG_OP='UPDATE' AND OLD.deleted_at IS NULL AND NEW.deleted_at IS NOT NULL
  AND EXISTS(SELECT 1 FROM knowledge_asset_lifecycles a WHERE a.tenant_id=OLD.tenant_id AND a.knowledge_id=OLD.id)
  AND NOT EXISTS(SELECT 1 FROM knowledge_trash_records tr WHERE tr.tenant_id=OLD.tenant_id
   AND tr.knowledge_id=OLD.id AND tr.restored_at IS NULL AND tr.trashed_at=NEW.deleted_at) THEN
  RAISE EXCEPTION 'retained asset deletion requires a recovery record';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER knowledge_asset_row_guard BEFORE UPDATE OR DELETE ON knowledges
 FOR EACH ROW EXECUTE FUNCTION protect_knowledge_asset_row();
CREATE FUNCTION protect_knowledge_asset_chunk() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE owner_id TEXT; owner_tenant BIGINT;
BEGIN
 IF TG_OP='DELETE' THEN owner_id:=OLD.knowledge_id; owner_tenant:=OLD.tenant_id;
 ELSE owner_id:=NEW.knowledge_id; owner_tenant:=NEW.tenant_id; END IF;
 PERFORM 1 FROM knowledges WHERE id=owner_id AND tenant_id=owner_tenant FOR UPDATE;
 IF EXISTS (SELECT 1 FROM knowledge_asset_lifecycles a WHERE a.tenant_id=owner_tenant AND a.knowledge_id=owner_id
  AND a.state<>'active') THEN RAISE EXCEPTION 'knowledge asset content is retained'; END IF;
 IF TG_OP='UPDATE' THEN
  IF EXISTS(SELECT 1 FROM knowledge_asset_lifecycles a WHERE a.tenant_id=OLD.tenant_id
   AND a.knowledge_id=OLD.knowledge_id AND a.state<>'active') THEN
   RAISE EXCEPTION 'knowledge asset content is retained';
  END IF;
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER knowledge_asset_chunk_guard BEFORE INSERT OR UPDATE OR DELETE ON chunks
 FOR EACH ROW EXECUTE FUNCTION protect_knowledge_asset_chunk();
CREATE FUNCTION protect_knowledge_asset_resource() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF EXISTS(SELECT 1 FROM resource_bindings b WHERE b.resource_id=OLD.id AND b.owner_type='knowledge_asset') THEN
  IF TG_OP='DELETE' THEN RAISE EXCEPTION 'knowledge asset resource is retained'; END IF;
  IF NEW.deleted_at IS NOT NULL OR NEW.state<>'active' OR NEW.lifecycle<>'persistent' OR NEW.expires_at IS NOT NULL
   OR NEW.id IS DISTINCT FROM OLD.id OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
   OR NEW.handle IS DISTINCT FROM OLD.handle
   OR NEW.storage_backend_id IS DISTINCT FROM OLD.storage_backend_id OR NEW.provider IS DISTINCT FROM OLD.provider
   OR NEW.physical_path IS DISTINCT FROM OLD.physical_path OR NEW.location_hash IS DISTINCT FROM OLD.location_hash
   OR NEW.content_hash IS DISTINCT FROM OLD.content_hash OR NEW.size IS DISTINCT FROM OLD.size THEN
   RAISE EXCEPTION 'knowledge asset resource is retained';
  END IF;
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER knowledge_asset_resource_guard BEFORE UPDATE OR DELETE ON resources
 FOR EACH ROW EXECUTE FUNCTION protect_knowledge_asset_resource();
CREATE FUNCTION protect_knowledge_asset_binding() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF OLD.owner_type='knowledge_asset' THEN RAISE EXCEPTION 'knowledge asset retention cannot be released'; END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER knowledge_asset_binding_guard BEFORE UPDATE OR DELETE ON resource_bindings
 FOR EACH ROW EXECUTE FUNCTION protect_knowledge_asset_binding();

CREATE FUNCTION protect_knowledge_asset_source() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE source_id TEXT; external_key TEXT;
BEGIN
 source_id:=NEW.metadata::jsonb->>'datasource_id';
 external_key:=COALESCE(NULLIF(NEW.metadata::jsonb->>'sink_external_id',''),NEW.metadata::jsonb->>'external_id');
 IF source_id IS NOT NULL AND external_key IS NOT NULL AND EXISTS(
  SELECT 1 FROM knowledge_sync_suppressions s WHERE s.tenant_id=NEW.tenant_id
   AND s.data_source_id=source_id AND s.external_id=external_key AND s.released_at IS NULL) THEN
  RAISE EXCEPTION 'source identity is suppressed by asset trash';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER knowledge_asset_source_guard BEFORE INSERT OR UPDATE OF metadata ON knowledges
 FOR EACH ROW EXECUTE FUNCTION protect_knowledge_asset_source();
