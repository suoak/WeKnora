-- Synthetic fixture DDL only. Never used by application startup or migrations.
CREATE TABLE tenants(id bigint PRIMARY KEY,name text,status text DEFAULT 'active',business text DEFAULT 'synthetic',created_at timestamptz DEFAULT now(),updated_at timestamptz DEFAULT now(),deleted_at timestamptz);
CREATE TABLE users(id text PRIMARY KEY,username text,email text,password_hash text DEFAULT 'synthetic',tenant_id bigint,is_active boolean DEFAULT true,is_system_admin boolean DEFAULT false,created_at timestamptz DEFAULT now(),updated_at timestamptz DEFAULT now(),deleted_at timestamptz);
CREATE TABLE tenant_members(id bigserial PRIMARY KEY,user_id text,tenant_id bigint,role text DEFAULT 'viewer',joined_at timestamptz DEFAULT now(),status text DEFAULT 'active',created_at timestamptz DEFAULT now(),updated_at timestamptz DEFAULT now(),deleted_at timestamptz);
CREATE TABLE tenant_api_keys(id bigint PRIMARY KEY,tenant_id bigint,owner_user_id text,scope_type text DEFAULT 'user_mcp',personal_scope_mode text DEFAULT 'dynamic_all',name text DEFAULT 'synthetic',key_hash text,token_hint varchar(16) NOT NULL DEFAULT '',knowledge_base_ids jsonb DEFAULT '[]',api_key text DEFAULT '',capabilities jsonb DEFAULT '["retrieve","enterprise_retrieve"]',full_access boolean DEFAULT false,revoked_at timestamptz,expires_at timestamptz,last_used_at timestamptz,created_at timestamptz DEFAULT now(),updated_at timestamptz DEFAULT now());
-- Mirror the credential category and check from 003075.
ALTER TABLE tenant_api_keys
    ADD COLUMN IF NOT EXISTS identity_only BOOLEAN NOT NULL DEFAULT false;

ALTER TABLE tenant_api_keys
    DROP CONSTRAINT IF EXISTS chk_tenant_api_keys_identity_only;

ALTER TABLE tenant_api_keys
    ADD CONSTRAINT chk_tenant_api_keys_identity_only CHECK (
        identity_only = false OR (
            scope_type = 'user_mcp'
            AND owner_user_id IS NOT NULL
            AND tenant_id IS NULL
            AND full_access = false
            AND personal_scope_mode = 'fixed'
            AND capabilities = '[]'::jsonb
            AND knowledge_base_ids = '[]'::jsonb
        )
    );
CREATE TABLE api_key_tenant_scopes(id bigserial PRIMARY KEY,api_key_id bigint,tenant_id bigint,kb_scope_mode text DEFAULT 'all');
CREATE TABLE api_key_kb_scopes(id bigserial PRIMARY KEY,api_key_id bigint,tenant_id bigint,api_key_tenant_scope_id bigint,knowledge_base_id text,source_type text,kb_share_id text);
CREATE TABLE knowledge_bases(id text PRIMARY KEY,tenant_id bigint,name text,type text DEFAULT 'document',description text DEFAULT '',embedding_model_id text DEFAULT 'synthetic',summary_model_id text DEFAULT 'synthetic',indexing_strategy jsonb,is_temporary boolean DEFAULT false,created_at timestamptz DEFAULT now(),updated_at timestamptz DEFAULT now(),deleted_at timestamptz);
CREATE TABLE tenant_portal_configs(tenant_id bigint PRIMARY KEY,status text DEFAULT 'published',display_name text DEFAULT 'synthetic',created_by text DEFAULT 'synthetic',updated_by text DEFAULT 'synthetic');
CREATE TABLE enterprise_space_policies(tenant_id bigint PRIMARY KEY,state text,policy text,content_class text,source_acl_state text,inherit_new_ordinary boolean,revision bigint,proposed_by text,reviewed_by text,updated_by text,reason text,resource_version text,reviewed_at timestamptz,updated_at timestamptz);
CREATE TABLE kb_publication_policies(LIKE enterprise_space_policies INCLUDING DEFAULTS);
ALTER TABLE kb_publication_policies DROP COLUMN tenant_id;
ALTER TABLE kb_publication_policies ADD COLUMN knowledge_base_id text PRIMARY KEY;
CREATE TABLE knowledge_access_policies(LIKE enterprise_space_policies INCLUDING DEFAULTS);
ALTER TABLE knowledge_access_policies DROP COLUMN tenant_id;
ALTER TABLE knowledge_access_policies ADD COLUMN knowledge_id text PRIMARY KEY;
CREATE TABLE knowledges(id text PRIMARY KEY,tenant_id bigint,knowledge_base_id text,type text DEFAULT 'file',title text DEFAULT '',file_name text DEFAULT '',file_type text DEFAULT 'md',file_hash text DEFAULT '',source text DEFAULT 'synthetic-local',parse_status text DEFAULT 'completed',enable_status text DEFAULT 'enabled',channel text DEFAULT 'web',metadata jsonb DEFAULT '{}',custom_metadata jsonb DEFAULT '{}',created_at timestamptz DEFAULT now(),updated_at timestamptz DEFAULT now(),deleted_at timestamptz);
CREATE INDEX fixture_knowledge_kb ON knowledges(knowledge_base_id,id);
CREATE TABLE chunks(id text PRIMARY KEY,tenant_id bigint,knowledge_base_id text,knowledge_id text,content text DEFAULT 'ordinary synthetic',chunk_type text DEFAULT 'text',is_enabled boolean DEFAULT true,chunk_index int DEFAULT 0,content_revision bigint DEFAULT 1,parent_chunk_id text DEFAULT '',start_at int DEFAULT 0,end_at int DEFAULT 20,context_header text DEFAULT '',source_locators jsonb DEFAULT '[]',created_at timestamptz DEFAULT now(),updated_at timestamptz DEFAULT now(),deleted_at timestamptz);
CREATE INDEX fixture_chunk_doc ON chunks(knowledge_id,chunk_index,id);
CREATE TABLE document_access_epochs(knowledge_id text PRIMARY KEY,generation bigint,incarnation text);
CREATE TABLE knowledge_asset_lifecycles(tenant_id bigint,knowledge_id text,state text,version bigint DEFAULT 1,updated_at timestamptz DEFAULT now(),PRIMARY KEY(tenant_id,knowledge_id));
CREATE TABLE data_sources(id text PRIMARY KEY,tenant_id bigint,knowledge_base_id text,legacy_access_state text DEFAULT 'unmanaged',type text,owner_user_id text,created_at timestamptz DEFAULT now(),deleted_at timestamptz);
CREATE TABLE feishu_legacy_resources(id text PRIMARY KEY,knowledge_id text,knowledge_base_id text,state text);
CREATE TABLE feishu_private_kbs(kb_id text PRIMARY KEY,owner_id text,tenant_id bigint);
CREATE TABLE evaluation_runs(id text PRIMARY KEY,tenant_id bigint,kb_id text);
CREATE TABLE task_pending_ops(id bigserial PRIMARY KEY,scope text,scope_id text);
CREATE TABLE document_subject_grants(knowledge_id text,user_id text,operation text,revision bigint,expires_at timestamptz,revoked_at timestamptz);
ALTER TABLE knowledge_bases ADD COLUMN creator_id text DEFAULT 'alice';
ALTER TABLE knowledges ADD COLUMN embedding_model_id text DEFAULT 'synthetic';
ALTER TABLE feishu_legacy_resources ADD COLUMN source_revision text, ADD COLUMN generation bigint, ADD COLUMN updated_at timestamptz;
CREATE TABLE knowledge_asset_events(tenant_id bigint,knowledge_id text,cause text,to_version bigint);
CREATE TABLE knowledge_asset_policies(tenant_id bigint,knowledge_base_id text,version bigint,core_protected boolean,settings text);
CREATE TABLE organizations(id text PRIMARY KEY,deleted_at timestamptz);
CREATE TABLE organization_tenant_members(id text PRIMARY KEY,organization_id text,tenant_id bigint);
CREATE TABLE kb_shares(id text PRIMARY KEY,organization_id text,knowledge_base_id text,source_tenant_id bigint,deleted_at timestamptz);
ALTER TABLE kb_shares ADD COLUMN permission text, ADD COLUMN updated_at timestamptz;
CREATE TABLE agent_shares(id text PRIMARY KEY,organization_id text,agent_id text,source_tenant_id bigint,deleted_at timestamptz);
CREATE TABLE custom_agents(id text PRIMARY KEY,tenant_id bigint,deleted_at timestamptz);
CREATE TABLE models(id text PRIMARY KEY);
-- statement
CREATE FUNCTION fixture_document_epoch() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE previous_id text;next_id text;
BEGIN
 IF TG_TABLE_NAME='knowledges' THEN
  IF TG_OP='DELETE' THEN DELETE FROM document_access_epochs WHERE knowledge_id=OLD.id;RETURN OLD;END IF;
  next_id:=NEW.id;
 ELSE
  IF TG_OP<>'INSERT' THEN previous_id:=OLD.knowledge_id;END IF;
  IF TG_OP<>'DELETE' THEN next_id:=NEW.knowledge_id;END IF;
 END IF;
 IF previous_id IS NOT NULL AND previous_id IS DISTINCT FROM next_id THEN
  UPDATE document_access_epochs SET generation=generation+1 WHERE knowledge_id=previous_id;
 END IF;
 IF next_id IS NOT NULL AND EXISTS(SELECT 1 FROM knowledges WHERE id=next_id) THEN
  INSERT INTO document_access_epochs VALUES(next_id,1,replace(gen_random_uuid()::text,'-',''))
  ON CONFLICT(knowledge_id) DO UPDATE SET generation=document_access_epochs.generation+1;
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD;ELSE RETURN NEW;END IF;
END $$;
-- statement
CREATE FUNCTION fixture_epoch_truncate() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_TABLE_NAME='knowledges' THEN DELETE FROM document_access_epochs;
 ELSE UPDATE document_access_epochs SET generation=generation+1;END IF;
 RETURN NULL;
END $$;
-- statement
CREATE TRIGGER document_epoch_knowledges AFTER INSERT OR UPDATE OR DELETE ON knowledges FOR EACH ROW EXECUTE FUNCTION fixture_document_epoch();
CREATE TRIGGER document_epoch_chunks AFTER INSERT OR UPDATE OR DELETE ON chunks FOR EACH ROW EXECUTE FUNCTION fixture_document_epoch();
CREATE TRIGGER document_epoch_knowledges_truncate AFTER TRUNCATE ON knowledges FOR EACH STATEMENT EXECUTE FUNCTION fixture_epoch_truncate();
CREATE TRIGGER document_epoch_chunks_truncate AFTER TRUNCATE ON chunks FOR EACH STATEMENT EXECUTE FUNCTION fixture_epoch_truncate();
