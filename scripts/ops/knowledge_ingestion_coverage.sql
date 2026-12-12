-- Run with a read-only production credential, before any migration/backfill.
-- psql "$READONLY_DSN" -X -v ON_ERROR_STOP=1 -f scripts/ops/knowledge_ingestion_coverage.sql
-- Aggregate counts only. No person names, document bodies or source credentials.
-- resolved_documents counts identity/ownership evidence; confirmed_submitter_documents
-- excludes OAuth-only ownership and uses only submission evidence.
BEGIN TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY;
SET LOCAL statement_timeout = '60s';
WITH documents AS (
 SELECT id,tenant_id,knowledge_base_id,metadata FROM knowledges WHERE deleted_at IS NULL
), evidence AS (
 SELECT k.id,k.tenant_id,k.metadata->'submitter'->>'user_id' AS user_id,0 AS priority
 FROM documents k WHERE coalesce(k.metadata->'submitter'->>'user_id','')<>''
 UNION ALL
 SELECT k.id,k.tenant_id,m.user_id,1 FROM documents k JOIN feishu_personal_imports m
 ON m.knowledge_id=k.id AND m.kb_id=k.knowledge_base_id WHERE m.user_id<>'' AND m.auth_mode='user_oauth'
 UNION ALL
 SELECT k.id,k.tenant_id,a.actor_user_id,2 FROM documents k JOIN audit_logs a
 ON a.tenant_id=k.tenant_id AND a.scope_type='knowledge_base'
 AND (a.scope_id=k.knowledge_base_id OR EXISTS(SELECT 1 FROM knowledge_bases origin
 WHERE origin.id=a.scope_id AND origin.tenant_id=k.tenant_id))
 AND a.target_type='knowledge' AND a.target_id=k.id AND a.action='knowledge.created'
 AND a.outcome IN ('accepted','success') WHERE a.actor_user_id<>''
 AND ((coalesce(a.details->>'api_key_id','')='' AND coalesce(a.details->>'api_key_name','')='') OR EXISTS(SELECT 1 FROM tenant_api_keys key
 WHERE CAST(key.id AS TEXT)=a.details->>'api_key_id'
 AND (key.tenant_id=k.tenant_id OR EXISTS(SELECT 1 FROM api_key_tenant_scopes scope
 WHERE scope.api_key_id=key.id AND scope.tenant_id=k.tenant_id))
 AND key.scope_type='user_mcp' AND key.owner_user_id=a.actor_user_id))
), best AS (SELECT id,MIN(priority) AS priority FROM evidence GROUP BY id), chosen AS (
 SELECT e.id,e.tenant_id,MIN(e.user_id) AS user_id FROM evidence e JOIN best b ON b.id=e.id AND b.priority=e.priority
 GROUP BY e.id,e.tenant_id HAVING COUNT(DISTINCT e.user_id)=1
), unique_evidence AS (
 SELECT id,tenant_id,priority,MIN(user_id) AS user_id FROM evidence
 GROUP BY id,tenant_id,priority HAVING COUNT(DISTINCT user_id)=1
), verified AS (
 SELECT e.* FROM unique_evidence e JOIN users u ON u.id=e.user_id AND u.deleted_at IS NULL
 AND trim(u.username)<>'' AND u.id !~ '^system-[0-9]+$'
 AND (u.tenant_id=e.tenant_id OR EXISTS(SELECT 1 FROM tenant_members tm
 WHERE tm.user_id=u.id AND tm.tenant_id=e.tenant_id AND tm.status='active' AND tm.deleted_at IS NULL))
), resolved AS (
 SELECT c.id,c.tenant_id FROM chosen c JOIN verified v ON v.id=c.id AND v.user_id=c.user_id GROUP BY c.id,c.tenant_id
), submitter_best AS (
 SELECT id,MIN(priority) AS priority FROM evidence WHERE priority<>1 GROUP BY id
), submitter_chosen AS (
 SELECT e.id,e.tenant_id,MIN(e.user_id) AS user_id FROM evidence e
 JOIN submitter_best b ON b.id=e.id AND b.priority=e.priority
 GROUP BY e.id,e.tenant_id HAVING COUNT(DISTINCT e.user_id)=1
), submitters AS (
 SELECT c.id,c.tenant_id FROM submitter_chosen c
 JOIN verified v ON v.id=c.id AND v.user_id=c.user_id AND v.priority<>1 GROUP BY c.id,c.tenant_id
)
SELECT k.tenant_id,COUNT(*) AS total_documents,
 COUNT(*) FILTER(WHERE EXISTS(SELECT 1 FROM verified v WHERE v.id=k.id AND v.priority=0)) AS metadata_recoverable,
 COUNT(*) FILTER(WHERE EXISTS(SELECT 1 FROM verified v WHERE v.id=k.id AND v.priority=1)) AS personal_oauth_recoverable,
 COUNT(*) FILTER(WHERE EXISTS(SELECT 1 FROM verified v WHERE v.id=k.id AND v.priority=2)) AS knowledge_created_recoverable,
 COUNT(r.id) AS resolved_documents,COUNT(*)-COUNT(r.id) AS unconfirmed_documents,
 ROUND(100.0*COUNT(r.id)/NULLIF(COUNT(*),0),2) AS coverage_percent,
 COUNT(s.id) AS confirmed_submitter_documents,COUNT(*)-COUNT(s.id) AS unconfirmed_submitter_documents,
 ROUND(100.0*COUNT(s.id)/NULLIF(COUNT(*),0),2) AS submitter_coverage_percent
FROM documents k LEFT JOIN resolved r ON r.id=k.id LEFT JOIN submitters s ON s.id=k.id
GROUP BY k.tenant_id ORDER BY k.tenant_id;

WITH evidence AS (
 SELECT d.id,d.tenant_id,a.actor_user_id FROM data_sources d JOIN audit_logs a
 ON a.tenant_id=d.tenant_id AND a.scope_type='knowledge_base' AND a.scope_id=d.knowledge_base_id
 AND a.target_type='data_source' AND a.target_id=d.id AND a.action='datasource.created'
 AND a.outcome IN ('accepted','success') WHERE a.actor_user_id<>''
 AND ((coalesce(a.details->>'api_key_id','')='' AND coalesce(a.details->>'api_key_name','')='') OR EXISTS(SELECT 1 FROM tenant_api_keys key
 WHERE CAST(key.id AS TEXT)=a.details->>'api_key_id'
 AND (key.tenant_id=d.tenant_id OR EXISTS(SELECT 1 FROM api_key_tenant_scopes scope
 WHERE scope.api_key_id=key.id AND scope.tenant_id=d.tenant_id))
 AND key.scope_type='user_mcp' AND key.owner_user_id=a.actor_user_id))
), chosen AS (
 SELECT id,tenant_id,MIN(actor_user_id) AS user_id FROM evidence GROUP BY id,tenant_id HAVING COUNT(DISTINCT actor_user_id)=1
), verified AS (
 SELECT c.id FROM chosen c JOIN users u ON u.id=c.user_id AND u.deleted_at IS NULL
 AND trim(u.username)<>'' AND u.id !~ '^system-[0-9]+$'
 AND (u.tenant_id=c.tenant_id OR EXISTS(SELECT 1 FROM tenant_members tm
 WHERE tm.user_id=u.id AND tm.tenant_id=c.tenant_id AND tm.status='active' AND tm.deleted_at IS NULL))
)
SELECT d.tenant_id,COUNT(*) AS total_sources,COUNT(v.id) AS datasource_created_owner_recoverable,
 COUNT(*)-COUNT(v.id) AS unconfirmed_source_owners
FROM data_sources d LEFT JOIN verified v ON v.id=d.id GROUP BY d.tenant_id ORDER BY d.tenant_id;
ROLLBACK;
