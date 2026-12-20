-- Never remove recovery fences/history after the first lifecycle operation.
DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM knowledge_asset_events) OR EXISTS (SELECT 1 FROM knowledge_asset_lifecycles) THEN
  RAISE EXCEPTION 'asset lifecycle data exists; preserve schema and use forward rollback';
 END IF;
END $$;
DROP TABLE knowledge_asset_events;
DROP TABLE knowledge_asset_lifecycles;
