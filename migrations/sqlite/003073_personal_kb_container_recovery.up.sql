-- Dedicated recoverable personal knowledge-base container record. No physical
-- document, chunk, attachment or Wiki deletion is enabled by this schema.
CREATE TABLE knowledge_base_personal_recovery_grants (
 id VARCHAR(36) PRIMARY KEY,
 tenant_id BIGINT NOT NULL,
 knowledge_base_id VARCHAR(36) NOT NULL,
 owner_id VARCHAR(64) NOT NULL,
 kb_updated_at DATETIME NOT NULL,
 qualification_digest VARCHAR(64) NOT NULL,
 manifest_digest VARCHAR(64) NOT NULL,
 document_count INTEGER NOT NULL CHECK(document_count BETWEEN 0 AND 200),
 issued_at DATETIME NOT NULL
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
 kb_updated_at DATETIME NOT NULL,
 trashed_at DATETIME NOT NULL,
 restoring_at DATETIME,
 restored_at DATETIME,
 document_count INTEGER NOT NULL CHECK(document_count BETWEEN 0 AND 200),
 manifest TEXT NOT NULL,
 manifest_digest VARCHAR(64) NOT NULL,
 snapshot TEXT NOT NULL,
 created_at DATETIME NOT NULL,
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
CREATE TRIGGER knowledge_base_trash_record_immutable_update
 BEFORE UPDATE ON knowledge_base_trash_records
 WHEN NEW.id IS NOT OLD.id OR NEW.tenant_id IS NOT OLD.tenant_id
  OR NEW.knowledge_base_id IS NOT OLD.knowledge_base_id OR NEW.actor_id IS NOT OLD.actor_id
  OR NEW.operation_id IS NOT OLD.operation_id OR NEW.request_hash IS NOT OLD.request_hash
  OR NEW.reason IS NOT OLD.reason OR NEW.grant_id IS NOT OLD.grant_id
  OR NEW.kb_updated_at IS NOT OLD.kb_updated_at OR NEW.trashed_at IS NOT OLD.trashed_at
  OR NEW.document_count IS NOT OLD.document_count OR NEW.manifest IS NOT OLD.manifest
  OR NEW.manifest_digest IS NOT OLD.manifest_digest OR NEW.snapshot IS NOT OLD.snapshot
  OR NEW.created_at IS NOT OLD.created_at
  OR NOT (NEW.status=OLD.status
   OR (OLD.status='trashed' AND NEW.status='restoring')
   OR (OLD.status='restoring' AND NEW.status IN ('trashed','restored')))
  OR (OLD.restored_at IS NOT NULL AND NEW.restored_at IS NOT OLD.restored_at)
  OR (NEW.restored_at IS NOT NULL AND (NEW.status<>'restored' OR OLD.status NOT IN ('trashed','restoring')))
  OR (NEW.status='restored' AND NEW.restored_at IS NULL)
  OR (NEW.status='restoring' AND NEW.restoring_at IS NULL)
  OR (NEW.status='trashed' AND NEW.restoring_at IS NOT NULL)
 BEGIN SELECT RAISE(ABORT,'personal KB recovery record is immutable'); END;
CREATE TRIGGER knowledge_base_trash_record_delete_guard
 BEFORE DELETE ON knowledge_base_trash_records
 BEGIN SELECT RAISE(ABORT,'personal KB recovery record is retained'); END;
CREATE TRIGGER knowledge_base_trash_document_immutable_update
 BEFORE UPDATE ON knowledge_base_trash_documents
 WHEN NEW.tenant_id IS NOT OLD.tenant_id OR NEW.base_trash_record_id IS NOT OLD.base_trash_record_id
  OR NEW.knowledge_id IS NOT OLD.knowledge_id OR NEW.knowledge_trash_record_id IS NOT OLD.knowledge_trash_record_id
  OR NEW.ordinal IS NOT OLD.ordinal
 BEGIN SELECT RAISE(ABORT,'personal KB recovery document binding is immutable'); END;
CREATE TRIGGER knowledge_base_trash_document_delete_guard
 BEFORE DELETE ON knowledge_base_trash_documents
 BEGIN SELECT RAISE(ABORT,'personal KB recovery document binding is retained'); END;
CREATE TRIGGER knowledge_base_personal_grant_immutable_update
 BEFORE UPDATE ON knowledge_base_personal_recovery_grants
 WHEN NEW.id IS NOT OLD.id OR NEW.tenant_id IS NOT OLD.tenant_id
  OR NEW.knowledge_base_id IS NOT OLD.knowledge_base_id OR NEW.owner_id IS NOT OLD.owner_id
  OR NEW.kb_updated_at IS NOT OLD.kb_updated_at OR NEW.qualification_digest IS NOT OLD.qualification_digest
  OR NEW.manifest_digest IS NOT OLD.manifest_digest OR NEW.document_count IS NOT OLD.document_count
  OR NEW.issued_at IS NOT OLD.issued_at
 BEGIN SELECT RAISE(ABORT,'personal KB recovery grant is immutable'); END;
CREATE TRIGGER knowledge_base_personal_grant_delete_guard
 BEFORE DELETE ON knowledge_base_personal_recovery_grants
 BEGIN SELECT RAISE(ABORT,'personal KB recovery grant is retained'); END;
CREATE TRIGGER personal_kb_container_row_delete BEFORE DELETE ON knowledge_bases
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.tenant_id=OLD.tenant_id AND r.knowledge_base_id=OLD.id)
 BEGIN SELECT RAISE(ABORT,'personal KB recovery records are retained'); END;
CREATE TRIGGER personal_kb_container_row_update BEFORE UPDATE ON knowledge_bases
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.tenant_id=OLD.tenant_id AND r.knowledge_base_id=OLD.id)
  AND ((OLD.deleted_at IS NULL AND NEW.deleted_at IS NOT NULL
   AND NOT EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.tenant_id=OLD.tenant_id AND r.knowledge_base_id=OLD.id
    AND r.restored_at IS NULL AND r.status='trashed' AND r.trashed_at=NEW.deleted_at))
   OR (OLD.deleted_at IS NOT NULL AND NEW.deleted_at IS NULL
   AND NOT EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.tenant_id=OLD.tenant_id AND r.knowledge_base_id=OLD.id
    AND r.restored_at IS NULL AND r.status='restoring')))
 BEGIN SELECT RAISE(ABORT,'personal KB container recovery state is required'); END;

CREATE TABLE knowledge_base_recovery_attempts (
 id VARCHAR(36) PRIMARY KEY,
 tenant_id BIGINT NOT NULL,
 base_trash_record_id VARCHAR(36) NOT NULL REFERENCES knowledge_base_trash_records(id) ON DELETE RESTRICT,
 operation_id VARCHAR(64) NOT NULL,
 actor_id VARCHAR(64) NOT NULL,
 stage VARCHAR(16) NOT NULL CHECK (stage IN ('restore')),
 outcome VARCHAR(16) NOT NULL CHECK (outcome IN ('failed','succeeded')),
 reason_code VARCHAR(64) NOT NULL DEFAULT '',
 created_at DATETIME NOT NULL
);
CREATE INDEX idx_kb_recovery_attempts_record
 ON knowledge_base_recovery_attempts(tenant_id,base_trash_record_id,created_at);
CREATE TRIGGER knowledge_base_recovery_attempt_immutable_update
 BEFORE UPDATE ON knowledge_base_recovery_attempts
 BEGIN SELECT RAISE(ABORT,'personal KB recovery attempt is immutable'); END;
CREATE TRIGGER knowledge_base_recovery_attempt_delete_guard
 BEFORE DELETE ON knowledge_base_recovery_attempts
 BEGIN SELECT RAISE(ABORT,'personal KB recovery attempt is retained'); END;

CREATE TRIGGER kb_personal_guard_kb_shares BEFORE INSERT ON kb_shares
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND r.tenant_id=NEW.source_tenant_id AND r.knowledge_base_id=NEW.knowledge_base_id)
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_kb_shares_update BEFORE UPDATE ON kb_shares
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND ((r.tenant_id=OLD.source_tenant_id AND r.knowledge_base_id=OLD.knowledge_base_id)
   OR (r.tenant_id=NEW.source_tenant_id AND r.knowledge_base_id=NEW.knowledge_base_id)))
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_agent_shares BEFORE INSERT ON agent_shares
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND r.tenant_id=NEW.source_tenant_id)
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_agent_shares_update BEFORE UPDATE ON agent_shares
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND r.tenant_id IN (OLD.source_tenant_id,NEW.source_tenant_id))
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_portal BEFORE INSERT ON tenant_portal_configs
 WHEN (NEW.status IN ('published','archived') OR NEW.published_at IS NOT NULL)
 AND EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND r.tenant_id=NEW.tenant_id)
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_portal_update BEFORE UPDATE ON tenant_portal_configs
 WHEN (OLD.status IN ('published','archived') OR OLD.published_at IS NOT NULL
   OR NEW.status IN ('published','archived') OR NEW.published_at IS NOT NULL)
 AND EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND r.tenant_id IN (OLD.tenant_id,NEW.tenant_id))
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_publication_policy BEFORE INSERT ON kb_publication_policies
 WHEN EXISTS(SELECT 1 FROM knowledge_bases k JOIN knowledge_base_trash_records r
  ON r.tenant_id=k.tenant_id AND r.knowledge_base_id=k.id
  WHERE k.id=NEW.knowledge_base_id AND r.restored_at IS NULL)
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_publication_policy_update BEFORE UPDATE ON kb_publication_policies
 WHEN EXISTS(SELECT 1 FROM knowledge_bases k JOIN knowledge_base_trash_records r
  ON r.tenant_id=k.tenant_id AND r.knowledge_base_id=k.id
  WHERE k.id IN (OLD.knowledge_base_id,NEW.knowledge_base_id) AND r.restored_at IS NULL)
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_access_policy BEFORE INSERT ON knowledge_access_policies
 WHEN EXISTS(SELECT 1 FROM knowledges k JOIN knowledge_base_trash_records r
  ON r.tenant_id=k.tenant_id AND r.knowledge_base_id=k.knowledge_base_id
  WHERE k.id=NEW.knowledge_id AND r.restored_at IS NULL)
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_access_policy_update BEFORE UPDATE ON knowledge_access_policies
 WHEN EXISTS(SELECT 1 FROM knowledges k JOIN knowledge_base_trash_records r
  ON r.tenant_id=k.tenant_id AND r.knowledge_base_id=k.knowledge_base_id
  WHERE k.id IN (OLD.knowledge_id,NEW.knowledge_id) AND r.restored_at IS NULL)
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_document_grant BEFORE INSERT ON document_subject_grants
 WHEN EXISTS(SELECT 1 FROM knowledges k JOIN knowledge_base_trash_records r
  ON r.tenant_id=k.tenant_id AND r.knowledge_base_id=k.knowledge_base_id
  WHERE k.id=NEW.knowledge_id AND r.restored_at IS NULL)
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_document_grant_update BEFORE UPDATE ON document_subject_grants
 WHEN EXISTS(SELECT 1 FROM knowledges k JOIN knowledge_base_trash_records r
  ON r.tenant_id=k.tenant_id AND r.knowledge_base_id=k.knowledge_base_id
  WHERE k.id IN (OLD.knowledge_id,NEW.knowledge_id) AND r.restored_at IS NULL)
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_feishu_sharing BEFORE INSERT ON feishu_sharing_approvals
 WHEN EXISTS(SELECT 1 FROM knowledge_bases k JOIN knowledge_base_trash_records r
  ON r.tenant_id=k.tenant_id AND r.knowledge_base_id=k.id
  WHERE k.id=NEW.kb_id AND r.restored_at IS NULL)
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_feishu_sharing_update BEFORE UPDATE ON feishu_sharing_approvals
 WHEN EXISTS(SELECT 1 FROM knowledge_bases k JOIN knowledge_base_trash_records r
  ON r.tenant_id=k.tenant_id AND r.knowledge_base_id=k.id
  WHERE k.id IN (OLD.kb_id,NEW.kb_id) AND r.restored_at IS NULL)
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_data_sources BEFORE INSERT ON data_sources
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND r.tenant_id=NEW.tenant_id AND r.knowledge_base_id=NEW.knowledge_base_id)
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_data_sources_update BEFORE UPDATE ON data_sources
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND ((r.tenant_id=OLD.tenant_id AND r.knowledge_base_id=OLD.knowledge_base_id)
   OR (r.tenant_id=NEW.tenant_id AND r.knowledge_base_id=NEW.knowledge_base_id)))
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_feishu_legacy BEFORE INSERT ON feishu_legacy_resources
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND r.tenant_id=NEW.tenant_id AND r.knowledge_base_id=NEW.knowledge_base_id)
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_feishu_legacy_update BEFORE UPDATE ON feishu_legacy_resources
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND ((r.tenant_id=OLD.tenant_id AND r.knowledge_base_id=OLD.knowledge_base_id)
   OR (r.tenant_id=NEW.tenant_id AND r.knowledge_base_id=NEW.knowledge_base_id)))
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_feishu_personal BEFORE INSERT ON feishu_personal_imports
 WHEN EXISTS(SELECT 1 FROM knowledge_bases k JOIN knowledge_base_trash_records r
  ON r.tenant_id=k.tenant_id AND r.knowledge_base_id=k.id
  WHERE k.id=NEW.kb_id AND r.restored_at IS NULL)
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_feishu_personal_update BEFORE UPDATE ON feishu_personal_imports
 WHEN EXISTS(SELECT 1 FROM knowledge_bases k JOIN knowledge_base_trash_records r
  ON r.tenant_id=k.tenant_id AND r.knowledge_base_id=k.id
  WHERE k.id IN (OLD.kb_id,NEW.kb_id) AND r.restored_at IS NULL)
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_org_members BEFORE INSERT ON organization_tenant_members
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND r.tenant_id=NEW.tenant_id)
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_org_members_update BEFORE UPDATE ON organization_tenant_members
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND r.tenant_id IN (OLD.tenant_id,NEW.tenant_id))
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_org_requests BEFORE INSERT ON organization_join_requests
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND r.tenant_id=NEW.tenant_id)
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_org_requests_update BEFORE UPDATE ON organization_join_requests
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND r.tenant_id IN (OLD.tenant_id,NEW.tenant_id))
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_organizations BEFORE INSERT ON organizations
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND r.tenant_id=NEW.owner_tenant_id)
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_organizations_update BEFORE UPDATE OF owner_tenant_id ON organizations
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND r.tenant_id IN (OLD.owner_tenant_id,NEW.owner_tenant_id))
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_tenant_members_insert BEFORE INSERT ON tenant_members
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND r.tenant_id=NEW.tenant_id)
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;


CREATE TRIGGER kb_personal_guard_tenant_invitations_insert BEFORE INSERT ON tenant_invitations
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND r.tenant_id=NEW.tenant_id)
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;



CREATE TRIGGER kb_personal_guard_api_key_kb_scopes_insert BEFORE INSERT ON api_key_kb_scopes
 WHEN EXISTS(SELECT 1 FROM knowledge_bases k JOIN knowledge_base_trash_records r
  ON r.tenant_id=k.tenant_id AND r.knowledge_base_id=k.id
  WHERE k.id=NEW.knowledge_base_id AND r.restored_at IS NULL)
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_custom_agents_insert BEFORE INSERT ON custom_agents
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND r.tenant_id=NEW.tenant_id
  AND EXISTS(SELECT 1 FROM json_each(COALESCE(CASE WHEN json_valid(NEW.config) THEN json_extract(NEW.config,'$.knowledge_bases') ELSE '[]' END,'[]')) j
   WHERE j.value=r.knowledge_base_id))
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_custom_agents_update BEFORE UPDATE ON custom_agents
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND r.tenant_id IN (OLD.tenant_id,NEW.tenant_id)
  AND (EXISTS(SELECT 1 FROM json_each(COALESCE(CASE WHEN json_valid(OLD.config) THEN json_extract(OLD.config,'$.knowledge_bases') ELSE '[]' END,'[]')) j WHERE j.value=r.knowledge_base_id)
    OR EXISTS(SELECT 1 FROM json_each(COALESCE(CASE WHEN json_valid(NEW.config) THEN json_extract(NEW.config,'$.knowledge_bases') ELSE '[]' END,'[]')) j WHERE j.value=r.knowledge_base_id)))
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_mcp_endpoints_insert BEFORE INSERT ON mcp_endpoints
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND r.tenant_id=NEW.tenant_id AND (
   EXISTS(SELECT 1 FROM json_each(COALESCE(CASE WHEN json_valid(NEW.knowledge_base_ids) THEN json_extract(NEW.knowledge_base_ids,'$') ELSE '[]' END,'[]')) j WHERE j.value=r.knowledge_base_id)
   OR COALESCE(CASE WHEN json_valid(NEW.knowledge_base_ids) THEN json_array_length(json_extract(NEW.knowledge_base_ids,'$')) ELSE 0 END,0)=0))
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_mcp_endpoints_update BEFORE UPDATE ON mcp_endpoints
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND r.tenant_id IN (OLD.tenant_id,NEW.tenant_id) AND (
   EXISTS(SELECT 1 FROM json_each(COALESCE(CASE WHEN json_valid(NEW.knowledge_base_ids) THEN json_extract(NEW.knowledge_base_ids,'$') ELSE '[]' END,'[]')) j WHERE j.value=r.knowledge_base_id)
   OR COALESCE(CASE WHEN json_valid(NEW.knowledge_base_ids) THEN json_array_length(json_extract(NEW.knowledge_base_ids,'$')) ELSE 0 END,0)=0))
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_embed_channels_insert BEFORE INSERT ON embed_channels
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND r.tenant_id=NEW.tenant_id)
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_embed_channels_update BEFORE UPDATE ON embed_channels
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND r.tenant_id IN (OLD.tenant_id,NEW.tenant_id))
 BEGIN SELECT RAISE(ABORT,'personal KB recovery relation guard'); END;
CREATE TRIGGER kb_personal_guard_document_insert BEFORE INSERT ON knowledges
 WHEN EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
  AND r.tenant_id=NEW.tenant_id AND r.knowledge_base_id=NEW.knowledge_base_id)
 BEGIN SELECT RAISE(ABORT,'personal KB container is retained or restoring'); END;
CREATE TRIGGER kb_personal_guard_document_parent_move BEFORE UPDATE OF tenant_id,knowledge_base_id ON knowledges
 WHEN (NEW.knowledge_base_id IS NOT OLD.knowledge_base_id OR NEW.tenant_id IS NOT OLD.tenant_id)
  AND (EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
    AND r.tenant_id=NEW.tenant_id AND r.knowledge_base_id=NEW.knowledge_base_id)
   OR EXISTS(SELECT 1 FROM knowledge_base_trash_records r WHERE r.restored_at IS NULL
    AND r.tenant_id=OLD.tenant_id AND r.knowledge_base_id=OLD.knowledge_base_id))
 BEGIN SELECT RAISE(ABORT,'personal KB container is retained or restoring'); END;
