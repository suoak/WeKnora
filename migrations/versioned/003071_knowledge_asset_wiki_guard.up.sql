-- Retained Wiki bodies/history must survive old workers and housekeeping.
CREATE FUNCTION protect_knowledge_asset_wiki_page() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF EXISTS(SELECT 1 FROM knowledge_asset_wiki_holds h WHERE h.tenant_id=NEW.tenant_id AND h.page_id=NEW.id) THEN
   RAISE EXCEPTION 'retained Wiki identity cannot be replaced';
  END IF;
  RETURN NEW;
 END IF;
 IF EXISTS(SELECT 1 FROM knowledge_asset_wiki_holds h WHERE h.tenant_id=OLD.tenant_id AND h.page_id=OLD.id) THEN
  IF TG_OP='DELETE' THEN RAISE EXCEPTION 'Wiki asset is retained'; END IF;
  IF NEW.id IS DISTINCT FROM OLD.id OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
   OR EXISTS(SELECT 1 FROM knowledge_asset_wiki_holds h WHERE h.tenant_id=OLD.tenant_id
    AND h.page_id=OLD.id AND h.resolved_at IS NULL) THEN
   RAISE EXCEPTION 'Wiki contribution reconciliation required';
  END IF;
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER knowledge_asset_wiki_page_guard BEFORE INSERT OR UPDATE OR DELETE ON wiki_pages
 FOR EACH ROW EXECUTE FUNCTION protect_knowledge_asset_wiki_page();

CREATE FUNCTION protect_knowledge_asset_wiki_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='UPDATE' THEN
  PERFORM 1 FROM wiki_pages p WHERE (p.tenant_id=OLD.tenant_id AND p.id=OLD.page_id)
   OR (p.tenant_id=NEW.tenant_id AND p.id=NEW.page_id) ORDER BY p.id,p.tenant_id FOR UPDATE;
 ELSE
  PERFORM 1 FROM wiki_pages p WHERE p.tenant_id=OLD.tenant_id AND p.id=OLD.page_id FOR UPDATE;
 END IF;
 IF EXISTS(SELECT 1 FROM knowledge_asset_wiki_holds h WHERE h.tenant_id=OLD.tenant_id AND h.page_id=OLD.page_id) THEN
  RAISE EXCEPTION 'Wiki asset history is retained';
 END IF;
 IF TG_OP='UPDATE' THEN
  IF EXISTS(SELECT 1 FROM knowledge_asset_wiki_holds h WHERE h.tenant_id=NEW.tenant_id AND h.page_id=NEW.page_id) THEN
   RAISE EXCEPTION 'retained Wiki history cannot be replaced';
  END IF;
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER knowledge_asset_wiki_revision_guard BEFORE UPDATE OR DELETE ON wiki_page_revisions
 FOR EACH ROW EXECUTE FUNCTION protect_knowledge_asset_wiki_revision();

CREATE FUNCTION protect_knowledge_asset_wiki_hold() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  PERFORM 1 FROM wiki_pages p WHERE p.tenant_id=NEW.tenant_id AND p.id=NEW.page_id
   AND p.version=NEW.page_version FOR UPDATE;
  IF NOT FOUND THEN RAISE EXCEPTION 'Wiki page changed before retention'; END IF;
  RETURN NEW;
 END IF;
 IF TG_OP='DELETE' THEN RAISE EXCEPTION 'Wiki retention evidence cannot be deleted'; END IF;
 IF NEW.tenant_id IS DISTINCT FROM OLD.tenant_id OR NEW.page_id IS DISTINCT FROM OLD.page_id
  OR NEW.trash_record_id IS DISTINCT FROM OLD.trash_record_id OR NEW.knowledge_id IS DISTINCT FROM OLD.knowledge_id
  OR NEW.page_version IS DISTINCT FROM OLD.page_version OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
  RAISE EXCEPTION 'Wiki retention evidence is immutable';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER knowledge_asset_wiki_hold_guard BEFORE INSERT OR UPDATE OR DELETE ON knowledge_asset_wiki_holds
 FOR EACH ROW EXECUTE FUNCTION protect_knowledge_asset_wiki_hold();

CREATE FUNCTION protect_knowledge_asset_wiki_truncate() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF EXISTS(SELECT 1 FROM knowledge_asset_wiki_holds) THEN RAISE EXCEPTION 'Wiki assets are retained'; END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER knowledge_asset_wiki_page_truncate BEFORE TRUNCATE ON wiki_pages
 EXECUTE FUNCTION protect_knowledge_asset_wiki_truncate();
CREATE TRIGGER knowledge_asset_wiki_revision_truncate BEFORE TRUNCATE ON wiki_page_revisions
 EXECUTE FUNCTION protect_knowledge_asset_wiki_truncate();
CREATE TRIGGER knowledge_asset_wiki_hold_truncate BEFORE TRUNCATE ON knowledge_asset_wiki_holds
 EXECUTE FUNCTION protect_knowledge_asset_wiki_truncate();
