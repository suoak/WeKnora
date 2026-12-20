CREATE TEMP TABLE IF NOT EXISTS knowledge_wiki_rollback_guard(safe INTEGER CHECK(safe=1));
DELETE FROM knowledge_wiki_rollback_guard;
INSERT INTO knowledge_wiki_rollback_guard(safe)
 SELECT CASE WHEN EXISTS(SELECT 1 FROM knowledge_asset_lifecycles)
 OR EXISTS(SELECT 1 FROM knowledge_asset_wiki_holds) THEN 0 ELSE 1 END;
DROP TRIGGER knowledge_asset_wiki_page_insert;
DROP TRIGGER knowledge_asset_wiki_page_update;
DROP TRIGGER knowledge_asset_wiki_page_delete;
DROP TRIGGER knowledge_asset_wiki_revision_update;
DROP TRIGGER knowledge_asset_wiki_revision_delete;
DROP TRIGGER knowledge_asset_wiki_hold_update;
DROP TRIGGER knowledge_asset_wiki_hold_insert;
DROP TRIGGER knowledge_asset_wiki_hold_delete;
DROP TABLE knowledge_wiki_rollback_guard;
