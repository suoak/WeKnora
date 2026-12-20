-- Recoverable USER_TRASH only. Publication and derived-write rules remain unchanged.
CREATE TABLE feishu_asset_trash_admissions (
 transaction_id bigint NOT NULL, tenant_id bigint NOT NULL, knowledge_id varchar(36) NOT NULL,
 knowledge_base_id varchar(36) NOT NULL, resource_id varchar(64) NOT NULL REFERENCES feishu_legacy_resources(id),
 attempt_id varchar(36) NOT NULL, generation bigint NOT NULL CHECK(generation>0),
 attempt_digest varchar(32) NOT NULL, row_digest varchar(32) NOT NULL,
 trash_record_id varchar(36) NOT NULL REFERENCES knowledge_trash_records(id),
 actor_id varchar(64) NOT NULL, operation_id varchar(64) NOT NULL, journal_operation_id varchar(64) NOT NULL,
 request_hash varchar(64) NOT NULL, expected_version bigint NOT NULL CHECK(expected_version>=0),
 expected_updated_at timestamptz NOT NULL, trashed_at timestamptz NOT NULL,
 manifest_digest varchar(32) NOT NULL, snapshot_digest varchar(32) NOT NULL,
 hold_digest varchar(32) NOT NULL, binding_digest varchar(32) NOT NULL,
 cause text NOT NULL CHECK(cause='USER_TRASH'), consumed boolean NOT NULL DEFAULT false,
 PRIMARY KEY(transaction_id,knowledge_id)
);

CREATE FUNCTION knowhub_consume_feishu_asset_trash(o knowledges,n knowledges) RETURNS boolean
LANGUAGE plpgsql AS $$
DECLARE g feishu_asset_trash_admissions; r feishu_legacy_resources; a feishu_legacy_attempts;
 tr knowledge_trash_records; touched integer;
BEGIN
 SELECT * INTO g FROM feishu_asset_trash_admissions
 WHERE transaction_id=txid_current() AND knowledge_id=o.id FOR UPDATE;
 IF NOT FOUND THEN RETURN false; END IF;
 SELECT * INTO r FROM feishu_legacy_resources WHERE id=g.resource_id FOR UPDATE;
 SELECT * INTO a FROM feishu_legacy_attempts WHERE id=g.attempt_id FOR UPDATE;
 SELECT * INTO tr FROM knowledge_trash_records WHERE id=g.trash_record_id;
 IF g.consumed OR g.cause<>'USER_TRASH' OR g.tenant_id IS DISTINCT FROM o.tenant_id
 OR g.knowledge_base_id IS DISTINCT FROM o.knowledge_base_id
 OR o.channel NOT IN ('feishu','feishu_drive','lark','lark_drive')
 OR o.deleted_at IS NOT NULL OR o.updated_at IS DISTINCT FROM g.expected_updated_at
 OR n.deleted_at IS DISTINCT FROM g.trashed_at OR n.deleted_at IS NULL
 OR (to_jsonb(n)-'deleted_at') IS DISTINCT FROM (to_jsonb(o)-'deleted_at')
 OR md5(to_jsonb(o)::text) IS DISTINCT FROM g.row_digest
 OR r.id IS NULL OR r.knowledge_id IS DISTINCT FROM o.id OR r.tenant_id IS DISTINCT FROM o.tenant_id
 OR r.knowledge_base_id IS DISTINCT FROM o.knowledge_base_id OR r.state IS DISTINCT FROM 'active'
 OR r.data_source_id IS DISTINCT FROM o.metadata->>'datasource_id'
 OR r.external_id IS DISTINCT FROM o.metadata->>'external_id'
 OR r.generation IS DISTINCT FROM g.generation OR r.current_attempt IS DISTINCT FROM g.attempt_id
 OR r.active_attempt IS DISTINCT FROM g.attempt_id OR a.id IS NULL
 OR a.status IS DISTINCT FROM 'published' OR a.resource_id IS DISTINCT FROM r.id
 OR a.generation IS DISTINCT FROM r.generation OR md5(to_jsonb(a)::text) IS DISTINCT FROM g.attempt_digest
 OR (SELECT count(*) FROM feishu_legacy_resources q WHERE q.knowledge_id=o.id OR
   (q.tenant_id=o.tenant_id AND q.knowledge_base_id=o.knowledge_base_id
    AND q.data_source_id=o.metadata->>'datasource_id' AND q.external_id=o.metadata->>'external_id'))<>1
 OR NOT EXISTS(SELECT 1 FROM data_sources d JOIN tenants t ON t.id=d.tenant_id
   JOIN knowledge_bases kb ON kb.id=d.knowledge_base_id AND kb.tenant_id=d.tenant_id
   WHERE d.id=r.data_source_id AND d.tenant_id=r.tenant_id AND d.knowledge_base_id=r.knowledge_base_id
   AND d.deleted_at IS NULL AND d.legacy_access_state='active' AND d.status IN ('active','error')
   AND d.type IN ('feishu','feishu_drive','lark','lark_drive') AND t.status='active'
   AND t.deleted_at IS NULL AND kb.deleted_at IS NULL)
 OR tr.id IS NULL OR tr.tenant_id IS DISTINCT FROM g.tenant_id OR tr.knowledge_id IS DISTINCT FROM o.id
 OR tr.knowledge_base_id IS DISTINCT FROM g.knowledge_base_id OR tr.actor_id IS DISTINCT FROM g.actor_id
 OR tr.operation_id IS DISTINCT FROM g.operation_id OR tr.request_hash IS DISTINCT FROM g.request_hash
 OR tr.trashed_at IS DISTINCT FROM g.trashed_at OR tr.restored_at IS NOT NULL
 OR md5(tr.manifest) IS DISTINCT FROM g.manifest_digest OR md5(tr.snapshot) IS DISTINCT FROM g.snapshot_digest
 OR EXISTS(SELECT 1 FROM knowledge_asset_lifecycles l WHERE l.tenant_id=o.tenant_id AND l.knowledge_id=o.id
   AND (l.state<>'active' OR l.version<>g.expected_version))
 OR COALESCE((SELECT l.version FROM knowledge_asset_lifecycles l WHERE l.tenant_id=o.tenant_id AND l.knowledge_id=o.id),0)<>g.expected_version
 OR NOT EXISTS(SELECT 1 FROM users u JOIN tenant_members m ON m.user_id=u.id
   WHERE u.id=g.actor_id AND u.is_active=true AND u.deleted_at IS NULL
   AND m.tenant_id=o.tenant_id AND m.status='active' AND m.deleted_at IS NULL AND m.role IN ('owner','admin','contributor'))
 OR NOT EXISTS(SELECT 1 FROM knowledge_sync_suppressions s WHERE s.tenant_id=o.tenant_id
   AND s.data_source_id=r.data_source_id AND s.external_id=r.external_id AND s.knowledge_id=o.id
   AND s.trash_record_id=g.trash_record_id AND s.released_at IS NULL)
 OR md5(COALESCE((SELECT jsonb_agg(to_jsonb(h) ORDER BY h.page_id) FROM knowledge_asset_wiki_holds h
   WHERE h.tenant_id=o.tenant_id AND h.knowledge_id=o.id AND h.trash_record_id=g.trash_record_id),'[]'::jsonb)::text) IS DISTINCT FROM g.hold_digest
 OR md5(COALESCE((SELECT jsonb_agg(jsonb_build_object('binding',to_jsonb(b),'resource',to_jsonb(sr)) ORDER BY b.id)
   FROM resource_bindings b JOIN resources sr ON sr.id=b.resource_id
   WHERE b.tenant_id=o.tenant_id AND b.owner_type='knowledge_asset' AND b.owner_id=g.trash_record_id),'[]'::jsonb)::text) IS DISTINCT FROM g.binding_digest
 OR EXISTS(SELECT 1 FROM resource_bindings b JOIN resources sr ON sr.id=b.resource_id
   WHERE b.tenant_id=o.tenant_id AND b.owner_type='knowledge' AND b.owner_id=o.id
   AND (sr.tenant_id<>o.tenant_id OR sr.state<>'active' OR sr.lifecycle<>'persistent' OR sr.deleted_at IS NOT NULL
   OR NOT EXISTS(SELECT 1 FROM resource_bindings p WHERE p.resource_id=sr.id AND p.tenant_id=o.tenant_id
     AND p.owner_type='knowledge_asset' AND p.owner_id=g.trash_record_id))) THEN
  RAISE EXCEPTION 'managed Feishu recoverable Trash admission rejected' USING ERRCODE='40001';
 END IF;
 UPDATE feishu_asset_trash_admissions SET consumed=true
 WHERE transaction_id=g.transaction_id AND knowledge_id=g.knowledge_id AND consumed=false;
 GET DIAGNOSTICS touched=ROW_COUNT;
 IF touched<>1 THEN RAISE EXCEPTION 'managed Feishu Trash admission already consumed' USING ERRCODE='40001'; END IF;
 RETURN true;
END $$;

CREATE FUNCTION knowhub_finish_feishu_asset_trash() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE g feishu_asset_trash_admissions;
BEGIN
 SELECT * INTO g FROM feishu_asset_trash_admissions
 WHERE transaction_id=NEW.transaction_id AND knowledge_id=NEW.knowledge_id FOR UPDATE;
 IF NOT FOUND OR NOT g.consumed OR g.transaction_id<>txid_current()
 OR NOT EXISTS(SELECT 1 FROM knowledge_asset_lifecycles l WHERE l.tenant_id=g.tenant_id
   AND l.knowledge_id=g.knowledge_id AND l.state='trashed' AND l.version=g.expected_version+1)
 OR NOT EXISTS(SELECT 1 FROM knowledge_asset_events e WHERE e.tenant_id=g.tenant_id
   AND e.knowledge_id=g.knowledge_id AND e.operation_id=g.journal_operation_id AND e.actor_id=g.actor_id
   AND e.from_state='active' AND e.to_state='trashed' AND e.from_version=g.expected_version
   AND e.to_version=g.expected_version+1 AND e.cause='USER_TRASH')
 OR NOT EXISTS(SELECT 1 FROM audit_logs a WHERE a.tenant_id=g.tenant_id AND a.actor_user_id=g.actor_id
   AND a.action='knowledge.trashed' AND a.scope_type='knowledge_base' AND a.scope_id=g.knowledge_base_id
   AND a.target_type='knowledge' AND a.target_id=g.knowledge_id AND a.outcome='success'
   AND a.details->>'record_id'=g.trash_record_id AND a.details->>'state'='trashed'
   AND a.details->>'version'=(g.expected_version+1)::text) THEN
  RAISE EXCEPTION 'managed Feishu Trash admission not atomically completed' USING ERRCODE='40001';
 END IF;
 DELETE FROM feishu_asset_trash_admissions WHERE transaction_id=g.transaction_id AND knowledge_id=g.knowledge_id AND consumed=true;
 RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER feishu_asset_trash_completion AFTER INSERT ON feishu_asset_trash_admissions
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION knowhub_finish_feishu_asset_trash();

CREATE OR REPLACE FUNCTION knowhub_feishu_legacy_write_fence() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE kid text; oldkid text; rid text; identity text; identities text[] := '{}';
 r feishu_legacy_resources; a feishu_legacy_attempts; g feishu_derived_write_grants;
BEGIN
 IF TG_TABLE_NAME='knowledges' THEN
  IF TG_OP<>'DELETE' THEN kid:=NEW.id; END IF;
  IF TG_OP<>'INSERT' THEN oldkid:=OLD.id; END IF;
  IF TG_OP<>'DELETE' AND NEW.channel IN ('feishu','feishu_drive','lark','lark_drive')
   AND COALESCE(NEW.metadata->>'datasource_id','')<>'' AND COALESCE(NEW.metadata->>'external_id','')<>'' THEN
   identities:=array_append(identities,NEW.tenant_id::text||':'||NEW.knowledge_base_id||':'||
    (NEW.metadata->>'datasource_id')||':'||(NEW.metadata->>'external_id'));
  END IF;
  IF TG_OP<>'INSERT' AND OLD.channel IN ('feishu','feishu_drive','lark','lark_drive')
   AND COALESCE(OLD.metadata->>'datasource_id','')<>'' AND COALESCE(OLD.metadata->>'external_id','')<>'' THEN
   identities:=array_append(identities,OLD.tenant_id::text||':'||OLD.knowledge_base_id||':'||
    (OLD.metadata->>'datasource_id')||':'||(OLD.metadata->>'external_id'));
  END IF;
 ELSE
  IF TG_OP<>'DELETE' THEN kid:=NEW.knowledge_id; END IF;
  IF TG_OP<>'INSERT' THEN oldkid:=OLD.knowledge_id; END IF;
  SELECT COALESCE(array_agg(DISTINCT k.tenant_id::text||':'||k.knowledge_base_id||':'||
   (k.metadata->>'datasource_id')||':'||(k.metadata->>'external_id')),'{}') INTO identities
   FROM knowledges k WHERE k.id IN (kid,oldkid) AND k.channel IN ('feishu','feishu_drive','lark','lark_drive')
   AND COALESCE(k.metadata->>'datasource_id','')<>'' AND COALESCE(k.metadata->>'external_id','')<>'';
 END IF;
 -- Drain earlier uncommitted writes before enrolling a legacy identity.
 FOR identity IN SELECT DISTINCT unnest(identities) ORDER BY 1 LOOP
  PERFORM pg_advisory_xact_lock(hashtextextended(identity,0));
 END LOOP;
 IF cardinality(identities)>0 OR EXISTS(SELECT 1 FROM feishu_legacy_resources WHERE knowledge_id IN (kid,oldkid)) THEN
  FOR identity IN SELECT DISTINCT x FROM unnest(ARRAY[kid,oldkid]) x WHERE x IS NOT NULL ORDER BY 1 LOOP
   PERFORM pg_advisory_xact_lock(hashtextextended('feishu-kid:'||identity,0));
  END LOOP;
 END IF;
 -- A one-use retained USER_TRASH transition is independent of source publication.
 IF TG_TABLE_NAME='knowledges' AND TG_OP='UPDATE' THEN
  IF knowhub_consume_feishu_asset_trash(OLD,NEW) THEN RETURN NEW; END IF;
 END IF;
 -- Derived grants never authorize INSERT/DELETE, chunks, embeddings, source
 -- identity or content fields. An old worker without a ticket keeps the exact
 -- original publication fence below.
 IF TG_TABLE_NAME='knowledges' AND TG_OP='UPDATE' THEN
  SELECT * INTO g FROM feishu_derived_write_grants
   WHERE transaction_id=txid_current() AND knowledge_id=OLD.id;
  IF FOUND THEN
   SELECT * INTO r FROM feishu_legacy_resources WHERE id=g.resource_id FOR UPDATE;
   SELECT * INTO a FROM feishu_legacy_attempts WHERE id=r.current_attempt;
   IF (SELECT count(*) FROM feishu_legacy_resources q WHERE q.knowledge_id=OLD.id
      OR q.tenant_id::text||':'||q.knowledge_base_id||':'||q.data_source_id||':'||q.external_id=ANY(identities))<>1
    OR r.id IS NULL OR a.id IS NULL OR r.knowledge_id IS DISTINCT FROM OLD.id OR r.state<>'active'
    OR r.tenant_id<>OLD.tenant_id OR r.knowledge_base_id<>OLD.knowledge_base_id
    OR r.generation<>g.generation OR r.current_attempt<>g.attempt_id
    OR r.active_attempt<>g.attempt_id OR a.status<>'published'
    OR a.resource_id<>r.id OR a.generation<>r.generation
    OR NOT EXISTS(SELECT 1 FROM data_sources d JOIN tenants t ON t.id=d.tenant_id
      JOIN knowledge_bases k ON k.id=d.knowledge_base_id AND k.tenant_id=d.tenant_id
      WHERE d.id=r.data_source_id AND d.tenant_id=r.tenant_id AND d.knowledge_base_id=r.knowledge_base_id
      AND d.deleted_at IS NULL AND d.legacy_access_state='active' AND d.status IN ('active','error')
      AND d.type IN ('feishu','feishu_drive','lark','lark_drive')
      AND t.status='active' AND t.deleted_at IS NULL AND k.deleted_at IS NULL)
    OR OLD.deleted_at IS NOT NULL OR OLD.parse_status<>'completed'
    OR NOT EXISTS(SELECT 1 FROM document_access_epochs e WHERE e.knowledge_id=OLD.id
      AND e.generation=g.epoch AND e.incarnation=g.incarnation)
    OR md5(to_jsonb(OLD)::text)<>g.row_digest
    OR EXISTS(SELECT 1 FROM jsonb_object_keys(g.patch) key
      WHERE key NOT IN ('description','profile','summary_status','metadata','updated_at'))
    OR (to_jsonb(NEW)-ARRAY['description','profile','summary_status','metadata','updated_at'])
      IS DISTINCT FROM (to_jsonb(OLD)-ARRAY['description','profile','summary_status','metadata','updated_at'])
    OR (to_jsonb(NEW)-'updated_at') IS DISTINCT FROM
       ((to_jsonb(OLD)||g.patch)-'updated_at')
    OR (COALESCE(NEW.metadata,'{}'::jsonb)-'derived') IS DISTINCT FROM
       (COALESCE(OLD.metadata,'{}'::jsonb)-'derived') THEN
     RAISE EXCEPTION 'Feishu derived write rejected: version or authority changed' USING ERRCODE='P0001';
   END IF;
   DELETE FROM feishu_derived_write_grants WHERE transaction_id=g.transaction_id AND knowledge_id=g.knowledge_id;
   RETURN NEW;
  END IF;
 END IF;

 FOR rid IN SELECT id FROM feishu_legacy_resources WHERE knowledge_id IN (kid,oldkid)
  OR tenant_id::text||':'||knowledge_base_id||':'||data_source_id||':'||external_id=ANY(identities) ORDER BY id LOOP
  SELECT * INTO r FROM feishu_legacy_resources WHERE id=rid FOR UPDATE;
  -- Local deletion has its own durable capability. It allows removal only;
  -- no old publisher can restore content or write a new version with it.
  IF r.state='deleted' AND r.quarantine_snapshot->>'deleted_by_user'='true' THEN
   IF TG_OP='DELETE' THEN
    CONTINUE;
   ELSIF TG_OP='UPDATE' AND TG_TABLE_NAME='knowledges'
     AND (to_jsonb(NEW)->>'parse_status'='deleting' OR to_jsonb(NEW)->>'deleted_at' IS NOT NULL)
     AND (to_jsonb(NEW)-ARRAY['parse_status','updated_at','deleted_at']) =
         (to_jsonb(OLD)-ARRAY['parse_status','updated_at','deleted_at']) THEN
    CONTINUE;
   ELSIF TG_OP='UPDATE' AND TG_TABLE_NAME='chunks' AND to_jsonb(NEW)->>'deleted_at' IS NOT NULL
     AND (to_jsonb(NEW)-ARRAY['updated_at','deleted_at']) =
         (to_jsonb(OLD)-ARRAY['updated_at','deleted_at']) THEN
    CONTINUE;
   ELSE
    RAISE EXCEPTION 'deleted Feishu document cannot be republished' USING ERRCODE='40001';
   END IF;
  END IF;
  -- Classification does not publish source content. Compare the complete row
  -- so no identity, content, permission, transfer or lifecycle field can change.
  IF TG_OP='UPDATE' AND TG_TABLE_NAME='knowledges' AND r.state<>'deleted'
    AND to_jsonb(OLD)->>'deleted_at' IS NULL
    AND to_jsonb(OLD)->>'parse_status' IS DISTINCT FROM 'deleting'
    AND (to_jsonb(NEW)-ARRAY['folder_path','updated_at']) =
        (to_jsonb(OLD)-ARRAY['folder_path','updated_at']) THEN
   CONTINUE;
  END IF;
  SELECT * INTO a FROM feishu_legacy_attempts WHERE id=r.current_attempt;
  IF a.id IS NULL OR a.generation<>r.generation OR a.status NOT IN ('ready','staging')
    OR a.lease_until<=clock_timestamp()
    OR current_setting('knowhub.feishu_attempt',true) IS DISTINCT FROM a.id
    OR current_setting('knowhub.feishu_nonce',true) IS DISTINCT FROM a.owner_nonce THEN
   RAISE EXCEPTION 'stale or unmanaged Feishu source write' USING ERRCODE='40001';
  END IF;
 END LOOP;
 IF TG_OP='DELETE' THEN RETURN OLD; ELSE RETURN NEW; END IF;
END $$;
