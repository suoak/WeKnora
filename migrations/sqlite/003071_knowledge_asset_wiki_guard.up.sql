CREATE TRIGGER knowledge_asset_wiki_page_insert BEFORE INSERT ON wiki_pages
 WHEN EXISTS(SELECT 1 FROM knowledge_asset_wiki_holds h WHERE h.tenant_id=NEW.tenant_id AND h.page_id=NEW.id)
 BEGIN SELECT RAISE(ABORT,'retained Wiki identity cannot be replaced'); END;
CREATE TRIGGER knowledge_asset_wiki_page_update BEFORE UPDATE ON wiki_pages
 WHEN EXISTS(SELECT 1 FROM knowledge_asset_wiki_holds h WHERE h.tenant_id=OLD.tenant_id AND h.page_id=OLD.id
 AND (h.resolved_at IS NULL OR NEW.id IS NOT OLD.id OR NEW.tenant_id IS NOT OLD.tenant_id))
 BEGIN SELECT RAISE(ABORT,'Wiki contribution reconciliation required'); END;
CREATE TRIGGER knowledge_asset_wiki_page_delete BEFORE DELETE ON wiki_pages
 WHEN EXISTS(SELECT 1 FROM knowledge_asset_wiki_holds h WHERE h.tenant_id=OLD.tenant_id AND h.page_id=OLD.id)
 BEGIN SELECT RAISE(ABORT,'Wiki asset is retained'); END;
CREATE TRIGGER knowledge_asset_wiki_revision_update BEFORE UPDATE ON wiki_page_revisions
 WHEN EXISTS(SELECT 1 FROM knowledge_asset_wiki_holds h
 WHERE (h.tenant_id=OLD.tenant_id AND h.page_id=OLD.page_id) OR (h.tenant_id=NEW.tenant_id AND h.page_id=NEW.page_id))
 BEGIN SELECT RAISE(ABORT,'Wiki asset history is retained'); END;
CREATE TRIGGER knowledge_asset_wiki_revision_delete BEFORE DELETE ON wiki_page_revisions
 WHEN EXISTS(SELECT 1 FROM knowledge_asset_wiki_holds h WHERE h.tenant_id=OLD.tenant_id AND h.page_id=OLD.page_id)
 BEGIN SELECT RAISE(ABORT,'Wiki asset history is retained'); END;
CREATE TRIGGER knowledge_asset_wiki_hold_update BEFORE UPDATE ON knowledge_asset_wiki_holds
 WHEN NEW.tenant_id IS NOT OLD.tenant_id OR NEW.page_id IS NOT OLD.page_id
 OR NEW.trash_record_id IS NOT OLD.trash_record_id OR NEW.knowledge_id IS NOT OLD.knowledge_id
 OR NEW.page_version IS NOT OLD.page_version OR NEW.created_at IS NOT OLD.created_at
 BEGIN SELECT RAISE(ABORT,'Wiki retention evidence is immutable'); END;
CREATE TRIGGER knowledge_asset_wiki_hold_insert BEFORE INSERT ON knowledge_asset_wiki_holds
 WHEN NOT EXISTS(SELECT 1 FROM wiki_pages p WHERE p.tenant_id=NEW.tenant_id AND p.id=NEW.page_id
 AND p.version=NEW.page_version)
 BEGIN SELECT RAISE(ABORT,'Wiki page changed before retention'); END;
CREATE TRIGGER knowledge_asset_wiki_hold_delete BEFORE DELETE ON knowledge_asset_wiki_holds
 BEGIN SELECT RAISE(ABORT,'Wiki retention evidence cannot be deleted'); END;
