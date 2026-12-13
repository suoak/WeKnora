-- A temporary CHECK guard fails before either drop if any fence/history exists.
CREATE TEMP TABLE IF NOT EXISTS knowledge_asset_rollback_guard (safe INTEGER CHECK(safe=1));
DELETE FROM knowledge_asset_rollback_guard;
INSERT INTO knowledge_asset_rollback_guard(safe)
 SELECT CASE WHEN EXISTS(SELECT 1 FROM knowledge_asset_events) OR EXISTS(SELECT 1 FROM knowledge_asset_lifecycles) THEN 0 ELSE 1 END;
DROP TABLE knowledge_asset_events;
DROP TABLE knowledge_asset_lifecycles;
DROP TABLE knowledge_asset_rollback_guard;
