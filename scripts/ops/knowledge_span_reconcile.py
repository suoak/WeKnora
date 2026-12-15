"""SQL-only, snapshot-bound closure of unused superseded manual roots.

This module never connects to a database. The operator must independently prove
queue idleness, save private backups, review the preview, and execute the apply
SQL once. It changes trace rows only, never document status or task ownership.
"""
import re
import uuid


def _scope(tenant, kb, knowledge_ids):
    if type(tenant) is not int or tenant <= 0:
        raise ValueError("positive tenant required")
    kb = str(uuid.UUID(kb))
    ids = [str(uuid.UUID(value)) for value in knowledge_ids]
    if not 1 <= len(ids) <= 14 or len(set(ids)) != len(ids):
        raise ValueError("one to fourteen distinct exact document IDs required")
    return tenant, kb, sorted(ids)


def candidate_sql(tenant, kb, knowledge_ids):
    tenant, kb, ids = _scope(tenant, kb, knowledge_ids)
    allowlist = ",".join("'" + value + "'" for value in ids)
    return f"""
SELECT r.id,r.knowledge_id,r.attempt,r.span_id,r.started_at,r.updated_at,
 n.attempt AS superseded_by_attempt,n.span_id AS superseded_by_span_id,
 n.started_at AS superseded_at,k.updated_at AS knowledge_updated_at,
 n.metadata->'ordinary_manual_revision' AS revision
FROM knowledge_processing_spans r JOIN knowledges k ON k.id=r.knowledge_id
JOIN knowledge_processing_spans n ON n.knowledge_id=r.knowledge_id AND n.kind='root'
 AND n.attempt=(SELECT max(s.attempt) FROM knowledge_processing_spans s WHERE s.knowledge_id=r.knowledge_id)
WHERE k.tenant_id={tenant} AND k.knowledge_base_id='{kb}' AND k.id IN ({allowlist})
 AND k.deleted_at IS NULL AND k.type='manual' AND k.source='manual' AND k.file_path=''
 AND k.channel IN ('api','web') AND k.parse_status='completed' AND k.pending_subtasks_count=0
 AND k.summary_status IN ('completed','none','') AND k.processed_at IS NOT NULL
 AND COALESCE(k.error_message,'')='' AND jsonb_typeof(k.metadata->'content')='string'
 AND r.kind='root' AND r.name='knowledge_processing' AND r.status='running'
 AND COALESCE(r.parent_span_id,'')='' AND COALESCE(r.metadata,'{{}}'::jsonb)='{{}}'::jsonb
 AND COALESCE(r.input,'{{}}'::jsonb)='{{}}'::jsonb AND COALESCE(r.output,'{{}}'::jsonb)='{{}}'::jsonb
 AND COALESCE(r.error_code,'')='' AND COALESCE(r.error_message,'')='' AND COALESCE(r.error_detail,'')=''
 AND r.finished_at IS NULL AND r.started_at IS NOT NULL
 AND n.status='done' AND n.attempt>r.attempt AND n.finished_at IS NOT NULL
 AND n.started_at>=r.started_at
 AND n.metadata->'ordinary_manual_revision'->>'content_sha256'=encode(sha256(convert_to(k.metadata->>'content','UTF8')),'hex')
 AND n.metadata->'ordinary_manual_revision'->'version'=to_jsonb(
  CASE WHEN k.metadata->'version' IS NULL THEN 1
   WHEN jsonb_typeof(k.metadata->'version')='number' AND (k.metadata->>'version') ~ '^-?[0-9]{{1,9}}$'
   THEN GREATEST((k.metadata->>'version')::int,1) ELSE NULL END)
 AND NOT EXISTS(SELECT 1 FROM knowledge_processing_spans o WHERE o.knowledge_id=r.knowledge_id AND o.attempt=r.attempt AND o.id<>r.id)
 AND NOT EXISTS(SELECT 1 FROM knowledge_processing_spans o WHERE o.knowledge_id=n.knowledge_id AND o.attempt=n.attempt AND ((o.kind='root' AND o.id<>n.id) OR o.status NOT IN ('done','failed','skipped','cancelled')))
 AND NOT EXISTS(SELECT 1 FROM knowledge_processing_spans o WHERE o.knowledge_id=r.knowledge_id AND o.attempt>r.attempt AND o.attempt<n.attempt AND o.status NOT IN ('done','failed','skipped','cancelled'))
 AND NOT EXISTS(SELECT 1 FROM jsonb_object_keys(CASE WHEN jsonb_typeof(k.metadata)='object' THEN k.metadata ELSE '{{}}'::jsonb END) j(key) WHERE j.key IN ('datasource_id','data_source_id','external_id','source_resource_id') OR j.key LIKE 'feishu%' OR j.key LIKE 'lark%')
 AND NOT EXISTS(SELECT 1 FROM feishu_legacy_resources x WHERE x.knowledge_id=k.id)
 AND NOT EXISTS(SELECT 1 FROM feishu_personal_resources x WHERE x.logical_knowledge_id=k.id)
 AND NOT EXISTS(SELECT 1 FROM feishu_private_kbs x WHERE x.kb_id=k.knowledge_base_id)
 AND NOT EXISTS(SELECT 1 FROM task_pending_ops x WHERE x.scope_id=k.id OR
  (x.scope='knowledge_base' AND x.scope_id=k.knowledge_base_id AND x.task_type IN ('wiki:ingest','wiki:finalize')))
 AND EXISTS(SELECT 1 FROM knowledge_bases b JOIN tenants t ON t.id=b.tenant_id WHERE b.id=k.knowledge_base_id AND b.tenant_id=k.tenant_id AND b.deleted_at IS NULL AND t.deleted_at IS NULL AND t.status='active')
""".strip()


def preview_sql(tenant, kb, knowledge_ids):
    query = candidate_sql(tenant, kb, knowledge_ids)
    return "BEGIN READ ONLY; SET LOCAL TimeZone='UTC';SET LOCAL statement_timeout='5s';\n" + _preview(query) + ";ROLLBACK;"


def _preview(query):
    return "WITH c AS (" + query + """), a AS (
 SELECT COALESCE(jsonb_agg(to_jsonb(c) ORDER BY knowledge_id,id),'[]'::jsonb) AS rows FROM c)
SELECT jsonb_build_object('count',jsonb_array_length(rows),'rows',rows,
 'fingerprint',encode(sha256(convert_to(rows::text,'UTF8')),'hex')) FROM a"""


def apply_sql(tenant, kb, knowledge_ids, fingerprint, repair_id):
    tenant, kb, ids = _scope(tenant, kb, knowledge_ids)
    if not re.fullmatch(r"[0-9a-f]{64}", fingerprint):
        raise ValueError("exact preview SHA256 required")
    repair_id = str(uuid.UUID(repair_id))
    query = candidate_sql(tenant, kb, ids)
    allowlist = ",".join("'" + value + "'" for value in ids)
    return f"""BEGIN ISOLATION LEVEL SERIALIZABLE; SET LOCAL TimeZone='UTC';SET LOCAL lock_timeout='200ms';SET LOCAL statement_timeout='5s';
DO $lock$ BEGIN
 PERFORM id FROM knowledges WHERE tenant_id={tenant} AND knowledge_base_id='{kb}' AND id IN ({allowlist}) ORDER BY id FOR UPDATE;
 PERFORM id FROM knowledge_processing_spans WHERE knowledge_id IN ({allowlist}) ORDER BY knowledge_id,attempt,id FOR UPDATE;
END $lock$;
CREATE TEMP TABLE span_reconcile_candidates ON COMMIT DROP AS {query};
DO $guard$ DECLARE actual text; total int; BEGIN
 SELECT count(*),encode(sha256(convert_to(COALESCE(jsonb_agg(to_jsonb(c) ORDER BY knowledge_id,id),'[]'::jsonb)::text,'UTF8')),'hex') INTO total,actual FROM span_reconcile_candidates c;
 IF total<>{len(ids)} OR (SELECT count(DISTINCT knowledge_id) FROM span_reconcile_candidates)<>{len(ids)} OR actual<>'{fingerprint}' THEN RAISE EXCEPTION 'span reconciliation preview changed'; END IF;
END $guard$;
CREATE TEMP TABLE span_reconcile_updated ON COMMIT DROP AS
WITH changed AS (UPDATE knowledge_processing_spans r SET status='skipped',
 metadata=COALESCE(r.metadata,'{{}}'::jsonb)||jsonb_build_object('closure_kind','unused_preopened_manual_attempt','superseded_by_attempt',c.superseded_by_attempt,'superseded_by_span_id',c.superseded_by_span_id,'closure_fingerprint','{fingerprint}','closure_repair_id','{repair_id}'),
 error_code='SUPERSEDED_EMPTY_ATTEMPT',error_message='Unused preopened manual attempt superseded before worker execution',
 finished_at=c.superseded_at,duration_ms=GREATEST(0,floor(extract(epoch FROM (c.superseded_at-r.started_at))*1000))::bigint,updated_at=clock_timestamp()
 FROM span_reconcile_candidates c WHERE r.id=c.id AND r.span_id=c.span_id AND r.knowledge_id=c.knowledge_id AND r.attempt=c.attempt AND r.status='running'
 RETURNING r.knowledge_id,r.attempt,r.span_id,r.status,r.finished_at,r.metadata)
SELECT * FROM changed;
DO $guard$ BEGIN IF (SELECT count(*) FROM span_reconcile_updated)<>{len(ids)} THEN RAISE EXCEPTION 'span reconciliation row count changed'; END IF; END $guard$;
SELECT jsonb_build_object('applied',true,'count',count(*),'repair_id','{repair_id}','rows',jsonb_agg(to_jsonb(u) ORDER BY knowledge_id)) FROM span_reconcile_updated u;
COMMIT;"""
