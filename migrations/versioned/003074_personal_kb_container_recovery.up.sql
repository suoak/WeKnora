-- Dedicated recoverable personal knowledge-base container record. No physical
-- document, chunk, attachment or Wiki deletion is enabled by this schema.
CREATE TABLE knowledge_base_personal_recovery_grants (
 id VARCHAR(36) PRIMARY KEY,
 tenant_id BIGINT NOT NULL,
 knowledge_base_id VARCHAR(36) NOT NULL,
 owner_id VARCHAR(64) NOT NULL,
 kb_updated_at TIMESTAMPTZ NOT NULL,
 qualification_digest VARCHAR(64) NOT NULL,
 manifest_digest VARCHAR(64) NOT NULL,
 document_count INTEGER NOT NULL CHECK(document_count BETWEEN 0 AND 200),
 issued_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX idx_kb_personal_recovery_grant_scope
 ON knowledge_base_personal_recovery_grants(tenant_id,knowledge_base_id,owner_id);

CREATE TABLE knowledge_base_trash_records (
 id VARCHAR(36) PRIMARY KEY,
 tenant_id BIGINT NOT NULL,
 knowledge_base_id VARCHAR(36) NOT NULL,
 actor_id VARCHAR(64) NOT NULL,
 operation_id VARCHAR(64) NOT NULL,
 request_hash VARCHAR(64) NOT NULL,
 reason TEXT NOT NULL DEFAULT '',
 status VARCHAR(16) NOT NULL DEFAULT 'trashed' CHECK (status IN ('trashed','restoring','restored')),
 grant_id VARCHAR(36) NOT NULL UNIQUE REFERENCES knowledge_base_personal_recovery_grants(id) ON DELETE RESTRICT,
 kb_updated_at TIMESTAMPTZ NOT NULL,
 trashed_at TIMESTAMPTZ NOT NULL,
 restoring_at TIMESTAMPTZ,
 restored_at TIMESTAMPTZ,
 document_count INTEGER NOT NULL CHECK(document_count BETWEEN 0 AND 200),
 manifest TEXT NOT NULL,
 manifest_digest VARCHAR(64) NOT NULL,
 snapshot TEXT NOT NULL,
 created_at TIMESTAMPTZ NOT NULL,
 UNIQUE(tenant_id,operation_id)
);
CREATE INDEX idx_kb_trash_tenant_actor ON knowledge_base_trash_records(tenant_id,actor_id,trashed_at);
CREATE UNIQUE INDEX idx_kb_trash_one_active_container
 ON knowledge_base_trash_records(tenant_id,knowledge_base_id) WHERE restored_at IS NULL;

CREATE TABLE knowledge_base_trash_documents (
 tenant_id BIGINT NOT NULL,
 base_trash_record_id VARCHAR(36) NOT NULL REFERENCES knowledge_base_trash_records(id) ON DELETE RESTRICT,
 knowledge_id VARCHAR(36) NOT NULL,
 knowledge_trash_record_id VARCHAR(36) NOT NULL REFERENCES knowledge_trash_records(id) ON DELETE RESTRICT,
 ordinal INTEGER NOT NULL CHECK(ordinal >= 0),
 PRIMARY KEY(tenant_id,base_trash_record_id,knowledge_id),
 UNIQUE(tenant_id,knowledge_trash_record_id)
);
CREATE INDEX idx_kb_trash_documents_record
 ON knowledge_base_trash_documents(tenant_id,base_trash_record_id,ordinal);

CREATE FUNCTION protect_personal_kb_recovery_record() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='DELETE' THEN RAISE EXCEPTION 'personal KB recovery evidence is retained'; END IF;
 IF NEW.id IS DISTINCT FROM OLD.id OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
  OR NEW.knowledge_base_id IS DISTINCT FROM OLD.knowledge_base_id OR NEW.actor_id IS DISTINCT FROM OLD.actor_id
  OR NEW.operation_id IS DISTINCT FROM OLD.operation_id OR NEW.request_hash IS DISTINCT FROM OLD.request_hash
  OR NEW.reason IS DISTINCT FROM OLD.reason OR NEW.grant_id IS DISTINCT FROM OLD.grant_id
  OR NEW.kb_updated_at IS DISTINCT FROM OLD.kb_updated_at OR NEW.trashed_at IS DISTINCT FROM OLD.trashed_at
  OR NEW.document_count IS DISTINCT FROM OLD.document_count OR NEW.manifest IS DISTINCT FROM OLD.manifest
  OR NEW.manifest_digest IS DISTINCT FROM OLD.manifest_digest OR NEW.snapshot IS DISTINCT FROM OLD.snapshot
  OR NEW.created_at IS DISTINCT FROM OLD.created_at OR NOT (NEW.status=OLD.status OR
   (OLD.status='trashed' AND NEW.status='restoring') OR (OLD.status='restoring' AND NEW.status IN ('trashed','restored'))) THEN
  RAISE EXCEPTION 'personal KB recovery record transition is invalid';
 END IF;
 IF OLD.restored_at IS NOT NULL AND NEW.restored_at IS DISTINCT FROM OLD.restored_at THEN RAISE EXCEPTION 'personal KB recovery restore timestamp is immutable'; END IF;
 IF NEW.status='restoring' AND NEW.restoring_at IS NULL THEN RAISE EXCEPTION 'personal KB recovery restoring time required'; END IF;
 IF NEW.status='trashed' AND NEW.restoring_at IS NOT NULL THEN RAISE EXCEPTION 'personal KB recovery trash time state invalid'; END IF;
 IF NEW.restored_at IS NOT NULL AND NEW.status<>'restored' THEN RAISE EXCEPTION 'personal KB recovery restored state required'; END IF;
 IF NEW.status='restored' AND NEW.restored_at IS NULL THEN RAISE EXCEPTION 'personal KB recovery restore time required'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER knowledge_base_trash_record_guard BEFORE UPDATE OR DELETE ON knowledge_base_trash_records
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_recovery_record();
CREATE FUNCTION protect_personal_kb_recovery_child() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'personal KB recovery evidence is immutable'; END $$;
CREATE TRIGGER knowledge_base_trash_document_guard BEFORE UPDATE OR DELETE ON knowledge_base_trash_documents
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_recovery_child();
CREATE TRIGGER knowledge_base_personal_grant_guard BEFORE UPDATE OR DELETE ON knowledge_base_personal_recovery_grants
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_recovery_child();
CREATE FUNCTION protect_personal_kb_container_row() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='DELETE' THEN
  IF EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.tenant_id=OLD.tenant_id AND r.knowledge_base_id=OLD.id) THEN
   RAISE EXCEPTION 'personal KB recovery records are retained';
  END IF;
  RETURN OLD;
 END IF;
 IF NEW.tenant_id IS DISTINCT FROM OLD.tenant_id OR NEW.id IS DISTINCT FROM OLD.id THEN
  IF EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.tenant_id=OLD.tenant_id AND r.knowledge_base_id=OLD.id) THEN
   RAISE EXCEPTION 'personal KB identity is retained';
  END IF;
 END IF;
 IF EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.tenant_id=OLD.tenant_id AND r.knowledge_base_id=OLD.id) THEN
  IF OLD.deleted_at IS NULL AND NEW.deleted_at IS NOT NULL THEN
   IF NOT EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.tenant_id=OLD.tenant_id AND r.knowledge_base_id=OLD.id
    AND r.restored_at IS NULL AND r.status='trashed' AND r.trashed_at=NEW.deleted_at) THEN
    RAISE EXCEPTION 'personal KB container trash requires a recovery record';
   END IF;
  END IF;
  IF OLD.deleted_at IS NOT NULL AND NEW.deleted_at IS NULL THEN
   IF NOT EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.tenant_id=OLD.tenant_id AND r.knowledge_base_id=OLD.id
    AND r.restored_at IS NULL AND r.status='restoring') THEN
    RAISE EXCEPTION 'personal KB container restore requires a restoring record';
   END IF;
  END IF;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER personal_kb_container_row_guard BEFORE UPDATE OR DELETE ON knowledge_bases
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_container_row();

CREATE TABLE knowledge_base_recovery_attempts (
 id VARCHAR(36) PRIMARY KEY,
 tenant_id BIGINT NOT NULL,
 base_trash_record_id VARCHAR(36) NOT NULL REFERENCES knowledge_base_trash_records(id) ON DELETE RESTRICT,
 operation_id VARCHAR(64) NOT NULL,
 actor_id VARCHAR(64) NOT NULL,
 stage VARCHAR(16) NOT NULL CHECK (stage IN ('restore')),
 outcome VARCHAR(16) NOT NULL CHECK (outcome IN ('failed','succeeded')),
 reason_code VARCHAR(64) NOT NULL DEFAULT '',
 created_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX idx_kb_recovery_attempts_record
 ON knowledge_base_recovery_attempts(tenant_id,base_trash_record_id,created_at);
CREATE FUNCTION protect_personal_kb_recovery_attempt() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 RAISE EXCEPTION 'personal KB recovery attempt evidence is immutable';
END $$;
CREATE TRIGGER knowledge_base_recovery_attempt_guard BEFORE UPDATE OR DELETE ON knowledge_base_recovery_attempts
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_recovery_attempt();

CREATE FUNCTION protect_personal_kb_relation() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
 old_tenant BIGINT; new_tenant BIGINT; old_kb TEXT; new_kb TEXT;
BEGIN
 IF TG_OP IN ('UPDATE','DELETE') THEN
  IF TG_TABLE_NAME='kb_shares' THEN old_tenant:=OLD.source_tenant_id; old_kb:=OLD.knowledge_base_id;
  ELSIF TG_TABLE_NAME='agent_shares' THEN old_tenant:=OLD.source_tenant_id;
  ELSIF TG_TABLE_NAME='tenant_portal_configs' THEN
   IF OLD.status IN ('published','archived') OR OLD.published_at IS NOT NULL THEN old_tenant:=OLD.tenant_id; END IF;
  ELSIF TG_TABLE_NAME='kb_publication_policies' THEN
   old_kb:=OLD.knowledge_base_id;
   SELECT k.tenant_id INTO old_tenant FROM knowledge_bases k WHERE k.id=OLD.knowledge_base_id;
  ELSIF TG_TABLE_NAME='knowledge_access_policies' OR TG_TABLE_NAME='document_subject_grants' THEN
   SELECT k.tenant_id,k.knowledge_base_id INTO old_tenant,old_kb FROM knowledges k WHERE k.id=OLD.knowledge_id;
  ELSIF TG_TABLE_NAME='feishu_sharing_approvals' THEN
   SELECT k.tenant_id,k.id INTO old_tenant,old_kb FROM knowledge_bases k WHERE k.id=OLD.kb_id;
  ELSIF TG_TABLE_NAME='data_sources' OR TG_TABLE_NAME='feishu_legacy_resources' THEN old_tenant:=OLD.tenant_id; old_kb:=OLD.knowledge_base_id;
  ELSIF TG_TABLE_NAME='feishu_personal_imports' THEN
   SELECT k.tenant_id,k.id INTO old_tenant,old_kb FROM knowledge_bases k WHERE k.id=OLD.kb_id;
  ELSIF TG_TABLE_NAME='organization_tenant_members' OR TG_TABLE_NAME='organization_join_requests' THEN old_tenant:=OLD.tenant_id;
  ELSIF TG_TABLE_NAME='organizations' THEN old_tenant:=OLD.owner_tenant_id;
  ELSIF TG_TABLE_NAME='tenant_members' OR TG_TABLE_NAME='tenant_invitations' THEN old_tenant:=OLD.tenant_id;
  ELSIF TG_TABLE_NAME='users' THEN old_tenant:=OLD.tenant_id;
  ELSIF TG_TABLE_NAME='api_key_kb_scopes' THEN
   SELECT k.tenant_id,k.id INTO old_tenant,old_kb FROM knowledge_bases k WHERE k.id=OLD.knowledge_base_id;
  ELSIF TG_TABLE_NAME='custom_agents' THEN old_tenant:=OLD.tenant_id;
  ELSIF TG_TABLE_NAME='mcp_endpoints' THEN old_tenant:=OLD.tenant_id;
  ELSIF TG_TABLE_NAME='embed_channels' THEN old_tenant:=OLD.tenant_id;
  END IF;
 END IF;
 IF TG_OP IN ('INSERT','UPDATE') THEN
  IF TG_TABLE_NAME='kb_shares' THEN new_tenant:=NEW.source_tenant_id; new_kb:=NEW.knowledge_base_id;
  ELSIF TG_TABLE_NAME='agent_shares' THEN new_tenant:=NEW.source_tenant_id;
  ELSIF TG_TABLE_NAME='tenant_portal_configs' THEN
   IF NEW.status IN ('published','archived') OR NEW.published_at IS NOT NULL THEN new_tenant:=NEW.tenant_id; END IF;
  ELSIF TG_TABLE_NAME='kb_publication_policies' THEN
   new_kb:=NEW.knowledge_base_id;
   SELECT k.tenant_id INTO new_tenant FROM knowledge_bases k WHERE k.id=NEW.knowledge_base_id;
  ELSIF TG_TABLE_NAME='knowledge_access_policies' OR TG_TABLE_NAME='document_subject_grants' THEN
   SELECT k.tenant_id,k.knowledge_base_id INTO new_tenant,new_kb FROM knowledges k WHERE k.id=NEW.knowledge_id;
  ELSIF TG_TABLE_NAME='feishu_sharing_approvals' THEN
   SELECT k.tenant_id,k.id INTO new_tenant,new_kb FROM knowledge_bases k WHERE k.id=NEW.kb_id;
  ELSIF TG_TABLE_NAME='data_sources' OR TG_TABLE_NAME='feishu_legacy_resources' THEN new_tenant:=NEW.tenant_id; new_kb:=NEW.knowledge_base_id;
  ELSIF TG_TABLE_NAME='feishu_personal_imports' THEN
   SELECT k.tenant_id,k.id INTO new_tenant,new_kb FROM knowledge_bases k WHERE k.id=NEW.kb_id;
  ELSIF TG_TABLE_NAME='organization_tenant_members' OR TG_TABLE_NAME='organization_join_requests' THEN new_tenant:=NEW.tenant_id;
  ELSIF TG_TABLE_NAME='organizations' THEN new_tenant:=NEW.owner_tenant_id;
  ELSIF TG_TABLE_NAME='tenant_members' OR TG_TABLE_NAME='tenant_invitations' THEN new_tenant:=NEW.tenant_id;
  ELSIF TG_TABLE_NAME='users' THEN
   IF TG_OP='UPDATE' AND NEW.tenant_id IS NOT DISTINCT FROM OLD.tenant_id THEN new_tenant:=NULL; ELSE new_tenant:=NEW.tenant_id; END IF;
  ELSIF TG_TABLE_NAME='api_key_kb_scopes' THEN
   SELECT k.tenant_id,k.id INTO new_tenant,new_kb FROM knowledge_bases k WHERE k.id=NEW.knowledge_base_id;
  ELSIF TG_TABLE_NAME='custom_agents' THEN new_tenant:=NEW.tenant_id;
  ELSIF TG_TABLE_NAME='mcp_endpoints' THEN new_tenant:=NEW.tenant_id;
  ELSIF TG_TABLE_NAME='embed_channels' THEN new_tenant:=NEW.tenant_id;
  END IF;
 END IF;
 IF old_tenant IS NOT NULL THEN
  PERFORM pg_advisory_xact_lock(hashtextextended('personal-kb:'||old_tenant::text,0));
  IF EXISTS(SELECT 1 FROM knowledge_base_trash_records tr
   WHERE tr.tenant_id=old_tenant AND tr.restored_at IS NULL
   AND (old_kb IS NULL OR tr.knowledge_base_id=old_kb)) THEN
   RAISE EXCEPTION 'personal KB recovery relation guard: %', TG_TABLE_NAME USING ERRCODE='23514';
  END IF;
 END IF;
 IF new_tenant IS NOT NULL THEN
  PERFORM pg_advisory_xact_lock(hashtextextended('personal-kb:'||new_tenant::text,0));
  IF EXISTS(SELECT 1 FROM knowledge_base_trash_records tr
   WHERE tr.tenant_id=new_tenant AND tr.restored_at IS NULL
   AND (new_kb IS NULL OR tr.knowledge_base_id=new_kb)) THEN
   RAISE EXCEPTION 'personal KB recovery relation guard: %', TG_TABLE_NAME USING ERRCODE='23514';
  END IF;
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER kb_personal_guard_kb_shares BEFORE INSERT OR UPDATE ON kb_shares
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_relation();
CREATE TRIGGER kb_personal_guard_agent_shares BEFORE INSERT OR UPDATE ON agent_shares
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_relation();
CREATE TRIGGER kb_personal_guard_portal BEFORE INSERT OR UPDATE ON tenant_portal_configs
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_relation();
CREATE TRIGGER kb_personal_guard_publication_policy BEFORE INSERT OR UPDATE ON kb_publication_policies
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_relation();
CREATE TRIGGER kb_personal_guard_access_policy BEFORE INSERT OR UPDATE ON knowledge_access_policies
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_relation();
CREATE TRIGGER kb_personal_guard_document_grant BEFORE INSERT OR UPDATE ON document_subject_grants
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_relation();
CREATE TRIGGER kb_personal_guard_feishu_sharing BEFORE INSERT OR UPDATE ON feishu_sharing_approvals
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_relation();
CREATE TRIGGER kb_personal_guard_data_sources BEFORE INSERT OR UPDATE ON data_sources
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_relation();
CREATE TRIGGER kb_personal_guard_feishu_legacy BEFORE INSERT OR UPDATE ON feishu_legacy_resources
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_relation();
CREATE TRIGGER kb_personal_guard_feishu_personal BEFORE INSERT OR UPDATE ON feishu_personal_imports
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_relation();
CREATE TRIGGER kb_personal_guard_org_members BEFORE INSERT OR UPDATE ON organization_tenant_members
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_relation();
CREATE TRIGGER kb_personal_guard_org_requests BEFORE INSERT OR UPDATE ON organization_join_requests
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_relation();
CREATE TRIGGER kb_personal_guard_organizations_insert BEFORE INSERT ON organizations
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_relation();
CREATE TRIGGER kb_personal_guard_organizations_update BEFORE UPDATE OF owner_tenant_id ON organizations
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_relation();

CREATE TRIGGER kb_personal_guard_tenant_members BEFORE INSERT ON tenant_members
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_relation();
CREATE TRIGGER kb_personal_guard_tenant_invitations BEFORE INSERT ON tenant_invitations
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_relation();
CREATE TRIGGER kb_personal_guard_api_key_kb_scopes BEFORE INSERT OR UPDATE ON api_key_kb_scopes
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_relation();
CREATE TRIGGER kb_personal_guard_custom_agents BEFORE INSERT OR UPDATE ON custom_agents
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_relation();
CREATE TRIGGER kb_personal_guard_mcp_endpoints BEFORE INSERT OR UPDATE ON mcp_endpoints
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_relation();
CREATE TRIGGER kb_personal_guard_embed_channels BEFORE INSERT OR UPDATE ON embed_channels
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_relation();

-- Ordinary document creation and cross-KB moves must participate in the same
-- parent lock as whole-container trash/restore: the trash transaction holds a
-- FOR UPDATE row lock on knowledge_bases while it fixes the manifest and
-- soft-deletes the container. This trigger takes the matching FOR SHARE lock
-- on the parent row(s), ordered by id for moves, then rechecks the retained
-- container record. A retained or restoring personal container never admits a
-- new active child row, and a concurrent create either commits before the
-- trash qualification (so trash must fail closed) or waits and is rejected.
CREATE FUNCTION protect_personal_kb_document_insert() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE locked_id TEXT; locked_deleted TIMESTAMPTZ;
BEGIN
 -- FOR SHARE waits for any in-flight container trash/restore transaction that
 -- holds the parent row FOR UPDATE, and EvalPlanQual returns the committed row
 -- version after the wait. A container that committed while we waited has
 -- deleted_at set, so the stale statement snapshot cannot admit a late insert.
 SELECT id,deleted_at INTO locked_id,locked_deleted FROM knowledge_bases
  WHERE id=NEW.knowledge_base_id AND tenant_id=NEW.tenant_id FOR SHARE;
 IF locked_id IS NULL THEN
  RETURN NEW;
 END IF;
 IF locked_deleted IS NOT NULL THEN
  RAISE EXCEPTION 'personal KB container is retained or restoring' USING ERRCODE='23514';
 END IF;
 IF EXISTS(SELECT 1 FROM knowledge_base_trash_records tr
  WHERE tr.tenant_id=NEW.tenant_id AND tr.knowledge_base_id=NEW.knowledge_base_id
   AND tr.restored_at IS NULL) THEN
  RAISE EXCEPTION 'personal KB container is retained or restoring' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER kb_personal_guard_document_insert BEFORE INSERT ON knowledges
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_document_insert();
CREATE FUNCTION protect_personal_kb_document_parent_move() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE first_id TEXT; second_id TEXT; locked_id TEXT; locked_deleted TIMESTAMPTZ;
BEGIN
 IF NEW.knowledge_base_id IS NOT DISTINCT FROM OLD.knowledge_base_id AND
  NEW.tenant_id IS NOT DISTINCT FROM OLD.tenant_id THEN
  RETURN NEW;
 END IF;
 -- Lock both parent rows in deterministic id order to avoid deadlocks between
 -- concurrent moves and container trash/restore. Source and destination both
 -- must remain live; EvalPlanQual yields committed versions after any wait.
 IF OLD.knowledge_base_id < NEW.knowledge_base_id THEN
  first_id:=OLD.knowledge_base_id; second_id:=NEW.knowledge_base_id;
 ELSE
  first_id:=NEW.knowledge_base_id; second_id:=OLD.knowledge_base_id;
 END IF;
 SELECT id,deleted_at INTO locked_id,locked_deleted FROM knowledge_bases
  WHERE id=first_id AND tenant_id=OLD.tenant_id FOR SHARE;
 IF NOT FOUND THEN
  SELECT id,deleted_at INTO locked_id,locked_deleted FROM knowledge_bases
   WHERE id=first_id AND tenant_id=NEW.tenant_id FOR SHARE;
 END IF;
 IF locked_deleted IS NOT NULL THEN
  RAISE EXCEPTION 'personal KB container is retained or restoring' USING ERRCODE='23514';
 END IF;
 SELECT id,deleted_at INTO locked_id,locked_deleted FROM knowledge_bases
  WHERE id=second_id AND tenant_id=OLD.tenant_id FOR SHARE;
 IF NOT FOUND THEN
  SELECT id,deleted_at INTO locked_id,locked_deleted FROM knowledge_bases
   WHERE id=second_id AND tenant_id=NEW.tenant_id FOR SHARE;
 END IF;
 IF locked_deleted IS NOT NULL THEN
  RAISE EXCEPTION 'personal KB container is retained or restoring' USING ERRCODE='23514';
 END IF;
 IF EXISTS(SELECT 1 FROM knowledge_base_trash_records tr
  WHERE tr.restored_at IS NULL AND
   ((tr.tenant_id=OLD.tenant_id AND tr.knowledge_base_id=OLD.knowledge_base_id) OR
    (tr.tenant_id=NEW.tenant_id AND tr.knowledge_base_id=NEW.knowledge_base_id))) THEN
  RAISE EXCEPTION 'personal KB container is retained or restoring' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER kb_personal_guard_document_parent_move BEFORE UPDATE OF tenant_id,knowledge_base_id ON knowledges
 FOR EACH ROW EXECUTE FUNCTION protect_personal_kb_document_parent_move();
