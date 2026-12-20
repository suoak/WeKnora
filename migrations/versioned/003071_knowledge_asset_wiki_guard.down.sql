DO $$ BEGIN
 IF EXISTS(SELECT 1 FROM knowledge_asset_lifecycles) OR EXISTS(SELECT 1 FROM knowledge_asset_wiki_holds) THEN
  RAISE EXCEPTION 'retained assets exist; use forward rollback';
 END IF;
END $$;
DROP TRIGGER knowledge_asset_wiki_page_guard ON wiki_pages;
DROP TRIGGER knowledge_asset_wiki_revision_guard ON wiki_page_revisions;
DROP TRIGGER knowledge_asset_wiki_hold_guard ON knowledge_asset_wiki_holds;
DROP TRIGGER knowledge_asset_wiki_page_truncate ON wiki_pages;
DROP TRIGGER knowledge_asset_wiki_revision_truncate ON wiki_page_revisions;
DROP TRIGGER knowledge_asset_wiki_hold_truncate ON knowledge_asset_wiki_holds;
DROP FUNCTION protect_knowledge_asset_wiki_page();
DROP FUNCTION protect_knowledge_asset_wiki_revision();
DROP FUNCTION protect_knowledge_asset_wiki_hold();
DROP FUNCTION protect_knowledge_asset_wiki_truncate();
