"""SQL-only retirement of exact, proven row-refused historical outputs.

Generated text is retained privately. This never publishes output, acknowledges
business contributions, changes model accounting, or creates generation work.
"""
import re
import json
import math
import uuid


def _hex(value):
    if not isinstance(value, str) or not re.fullmatch(r"[0-9a-f]{64}", value):
        raise ValueError("exact SHA256 required")
    return value


def _query(tenant, kb, proofs):
    if type(tenant) is not int or tenant <= 0 or not 1 <= len(proofs) <= 4:
        raise ValueError("positive tenant and one to four proven outputs required")
    kb = str(uuid.UUID(kb))
    keys = []
    documents = set()
    for proof in proofs:
        key = _hex(proof['checkpoint_key'])
        if key in keys:
            raise ValueError("duplicate checkpoint")
        keys.append(key)
        _hex(proof['result_sha256'])
        if not re.fullmatch(r'[a-z0-9][a-z0-9/_-]{0,254}', proof['page_slug']):
            raise ValueError('bounded canonical page slug required')
        docids = [str(uuid.UUID(value)) for value in proof['input_document_ids']]
        if not 1 <= len(docids) <= 14 or len(set(docids)) != len(docids):
            raise ValueError('bounded exact source document IDs required')
        documents.update(docids)
        if proof.get('later_source_refs_present') is not True or type(proof['loss_ratio']) not in (int, float) or not math.isfinite(proof['loss_ratio']) or not 0.20 < proof['loss_ratio'] <= 1:
            raise ValueError("exact row-refusal and later contribution proof required")
        if type(proof['input_page_version']) is not int or type(proof['later_published_version']) is not int or not 0 < proof['input_page_version'] < proof['later_published_version']:
            raise ValueError("strictly newer published version required")
    values = ','.join("('%s','%s',%d,%d,'%s'::jsonb,'%s')" % (p['checkpoint_key'], p['result_sha256'], p['input_page_version'], p['later_published_version'], json.dumps([str(uuid.UUID(value)) for value in p['input_document_ids']]),p['page_slug']) for p in proofs)
    document_literals = ','.join("'"+value+"'" for value in sorted(documents))
    key_literals = ','.join("'"+value+"'" for value in keys)
    return f"""SELECT c.checkpoint_key,c.page_slug,c.state,c.updated_at,c.result_sha256,
 encode(sha256(convert_to(c.result_json::text,'UTF8')),'hex') AS result_json_sha256,
 c.generation_attempts,c.reuse_attempts,c.input_fingerprints->'DocumentIDs' AS document_ids,
 p.id AS current_page_id,p.version AS current_page_version,p.updated_at AS current_page_updated_at,
 encode(sha256(convert_to(p.content,'UTF8')),'hex') AS current_page_content_sha256,
 v.page_sha256 AS current_page_provenance_sha256
FROM wiki_generation_checkpoints c
JOIN (VALUES {values}) expected(key,result_hash,old_version,new_version,document_ids,slug)
 ON c.checkpoint_key=expected.key AND c.result_sha256=expected.result_hash AND c.page_slug=expected.slug
 AND c.input_fingerprints->'DocumentIDs'=expected.document_ids
JOIN wiki_pages p ON p.id=c.input_fingerprints->>'PageID' AND p.slug=c.page_slug
JOIN wiki_mcp_provenance v ON v.page_id=p.id AND v.tenant_id=p.tenant_id AND v.knowledge_base_id=p.knowledge_base_id
WHERE c.tenant_id={tenant} AND c.knowledge_base_id='{kb}' AND c.checkpoint_key IN ({key_literals}) AND p.tenant_id=c.tenant_id
 AND p.knowledge_base_id=c.knowledge_base_id AND p.deleted_at IS NULL AND p.status='published'
 AND p.version=expected.new_version AND (c.input_fingerprints->>'PageRevision')=expected.old_version::text
 AND c.state IN ('generated','persistence_pending') AND COALESCE(c.persisted_page_id,'')=''
 AND COALESCE(c.persisted_page_etag,'')='' AND c.generation_attempts BETWEEN 1 AND 5
 AND c.result_json IS NOT NULL AND c.result_sha256 IS NOT NULL
 AND jsonb_typeof(c.input_fingerprints->'DocumentIDs')='array'
 AND jsonb_array_length(c.input_fingerprints->'DocumentIDs') BETWEEN 1 AND 14
 AND NOT EXISTS(SELECT 1 FROM task_pending_ops o WHERE o.scope='knowledge_base' AND o.scope_id=c.knowledge_base_id AND o.task_type IN ('wiki:ingest','wiki:finalize'))
 AND NOT EXISTS(SELECT 1 FROM jsonb_array_elements_text(c.input_fingerprints->'DocumentIDs') i(id)
  WHERE NOT EXISTS(SELECT 1 FROM knowledges k WHERE k.id=i.id AND k.tenant_id=c.tenant_id AND k.knowledge_base_id=c.knowledge_base_id AND k.deleted_at IS NULL AND k.parse_status='completed' AND k.pending_subtasks_count=0)
   OR NOT EXISTS(SELECT 1 FROM jsonb_array_elements_text(p.source_refs) ref(value) WHERE trim(split_part(ref.value,'|',1))=i.id)
   OR NOT EXISTS(SELECT 1 FROM knowledge_processing_spans failed JOIN knowledge_processing_spans succeeded ON succeeded.knowledge_id=failed.knowledge_id AND succeeded.attempt=failed.attempt AND succeeded.name=failed.name AND succeeded.status='done' AND succeeded.finished_at>failed.finished_at
    WHERE failed.knowledge_id=i.id AND failed.knowledge_id IN ({document_literals}) AND succeeded.knowledge_id IN ({document_literals}) AND failed.name='postprocess.wiki.page['||c.page_slug||']' AND failed.status='failed' AND failed.error_code='REDUCE_FAILED' AND failed.error_detail LIKE '%wiki page write dropped table rows the stored page still has%' AND failed.started_at<=c.updated_at AND failed.finished_at>=c.created_at))"""


def _aggregate(query):
    return "WITH c AS (" + query + """), a AS (SELECT COALESCE(jsonb_agg(to_jsonb(c) ORDER BY checkpoint_key),'[]'::jsonb) AS rows FROM c)
SELECT jsonb_build_object('count',jsonb_array_length(rows),'rows',rows,'fingerprint',encode(sha256(convert_to(rows::text,'UTF8')),'hex')) FROM a"""


def preview_sql(tenant, kb, proofs):
    return "BEGIN READ ONLY;SET LOCAL TimeZone='UTC';SET LOCAL statement_timeout='5s';" + _aggregate(_query(tenant, kb, proofs)) + ";ROLLBACK;"


def apply_sql(tenant, kb, proofs, fingerprint):
    fingerprint = _hex(fingerprint)
    query = _query(tenant, kb, proofs)
    keys = ','.join("'" + _hex(p['checkpoint_key']) + "'" for p in proofs)
    return f"""BEGIN ISOLATION LEVEL SERIALIZABLE;SET LOCAL TimeZone='UTC';SET LOCAL lock_timeout='200ms';SET LOCAL statement_timeout='5s';
DO $lock$ BEGIN
 PERFORM checkpoint_key FROM wiki_generation_checkpoints WHERE checkpoint_key IN ({keys}) ORDER BY checkpoint_key FOR UPDATE;
 PERFORM p.id FROM wiki_pages p JOIN wiki_generation_checkpoints c ON c.input_fingerprints->>'PageID'=p.id WHERE c.checkpoint_key IN ({keys}) ORDER BY p.id FOR UPDATE OF p;
END $lock$;
CREATE TEMP TABLE refused_checkpoint_candidates ON COMMIT DROP AS {query};
DO $guard$ DECLARE total int; actual text; BEGIN
 SELECT count(*),encode(sha256(convert_to(COALESCE(jsonb_agg(to_jsonb(c) ORDER BY checkpoint_key),'[]'::jsonb)::text,'UTF8')),'hex') INTO total,actual FROM refused_checkpoint_candidates c;
 IF total<>{len(proofs)} OR actual<>'{fingerprint}' THEN RAISE EXCEPTION 'refused checkpoint preview changed'; END IF;
END $guard$;
CREATE TEMP TABLE refused_checkpoint_updated ON COMMIT DROP AS WITH changed AS (
 UPDATE wiki_generation_checkpoints c SET state='failed',last_error_class='table_row_preservation_refused',updated_at=clock_timestamp()
 FROM refused_checkpoint_candidates candidate WHERE c.checkpoint_key=candidate.checkpoint_key AND c.state=candidate.state AND c.result_sha256=candidate.result_sha256
 RETURNING c.checkpoint_key,c.page_slug,c.state,c.last_error_class,c.result_sha256,c.generation_attempts,c.reuse_attempts)
SELECT * FROM changed;
DO $guard$ BEGIN IF (SELECT count(*) FROM refused_checkpoint_updated)<>{len(proofs)} THEN RAISE EXCEPTION 'refused checkpoint update count changed'; END IF;END $guard$;
SELECT jsonb_build_object('applied',true,'count',count(*),'preview_fingerprint','{fingerprint}','rows',jsonb_agg(to_jsonb(c) ORDER BY checkpoint_key)) FROM refused_checkpoint_updated c;COMMIT;"""
