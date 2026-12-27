"""Metadata-only diagnostic projections. No channels, identifiers or credentials."""
import re, datetime
ERRORS = ('NONE', 'MAP_FAILED', 'FINALIZE_ENQUEUE_FAILED', 'INPUT_SNAPSHOT_CHANGED', 'STRICT_TABLE_REVIEW_REQUIRED', 'SOURCE_VERIFICATION_REQUIRED', 'MAP_CHECKPOINT_PERSIST_FAILED', 'RECOVERY_MAP_UNFINISHED', 'WIKI_TRIGGER_ENQUEUE_FAILED', 'FINALIZING_HANDOFF_FAILED', 'OTHER_CLOSED')
PHASES = ('docreader', 'chunking', 'embedding', 'multimodal', 'postprocess', 'wiki', 'wiki_page', 'other')
QUERY_NAMES = ('identity_gate', 'phase_summary', 'durable_queue', 'block_delta', 'index_probe')
UNKNOWN = ('redis_trigger_active_retry_archive', 'active_generation_lease_ttl', 'live_source_authority', 'current_dependency_fingerprint', 'review_fence_and_housekeeping_enabled', 'exact_attempt_committed_page_receipt', 'exact_attempt_physical_call_receipt', 'actual_vector_index_and_retrieval', 'current_wiki_page_existence')
ENUMS = {'phases': PHASES, 'errors': ERRORS, 'block_state': ('ABSENT', 'blocked', 'resolved', 'OTHER_CLOSED'), 'field_state': ('NOT_PRESENT', 'MISSING', 'NULL', 'EMPTY', 'KNOWN', 'OTHER_CLOSED', 'WRONG_TYPE'), 'reason': ('NOT_PRESENT', 'NONE', 'source_verification_required', 'verified_regeneration_required', 'strict_table_review_required', 'strict_table_configuration_required', 'OTHER_CLOSED'), 'fingerprint': ('NOT_PRESENT', 'MISSING', 'NULL', 'EMPTY', 'VALID', 'INVALID'), 'relation': ('SAME_VALID', 'DIFFERENT_VALID', 'NOT_COMPARABLE'), 'time': ('NOT_PRESENT', 'MISSING', 'NULL', 'EMPTY', 'ZERO', 'VALID_NONZERO', 'INVALID'), 'index': ('NO_CHUNK_ROWS', 'PRESENT_MARKER', 'NOT_PROVEN', 'NO_MARKER_IN_COMPLETE_PROBE')}

def sql_literal(x):
    if type(x) is int and x >= 0:
        return str(x)
    if not isinstance(x, str) or not re.fullmatch('[A-Za-z0-9_-]+', x):
        raise ValueError('INVALID_SCOPE')
    return "'" + x + "'"

def make_plan(position, tenant, kb, kid, op, attempt, old_fingerprint):
    (t, b, k, o, a) = map(sql_literal, (tenant, kb, kid, op, attempt))
    astr = sql_literal(str(attempt))
    prior_valid = isinstance(old_fingerprint, str) and bool(re.fullmatch('[0-9a-f]{64}', old_fingerprint))
    fp = sql_literal(old_fingerprint) if prior_valid else "''"
    queries = []

    def add(name, body, columns):
        queries.append({'name': name, 'sql': "SELECT COALESCE(json_agg(row_to_json(r)),'[]'::json) FROM (" + body + ') r;', 'columns': columns})
    add('identity_gate', f"SELECT EXISTS(SELECT 1 FROM knowledges k WHERE k.id={k} AND k.tenant_id={t} AND k.knowledge_base_id={b} AND k.deleted_at IS NULL AND k.parse_status='finalizing') AND (SELECT COALESCE(MAX(attempt),0)={a} FROM knowledge_processing_spans WHERE knowledge_id={k}) AND EXISTS(SELECT 1 FROM task_pending_ops p WHERE p.id={o} AND p.tenant_id={t} AND p.scope='knowledge_base' AND p.scope_id={b} AND p.dedup_key={k} AND p.task_type='wiki:ingest' AND p.op='ingest' AND p.payload->>'knowledge_id'={k} AND p.payload->>'op'='ingest' AND p.payload->>'attempt'={astr}) AS identity_matches,(SELECT COUNT(*)=1 AND bool_and(version=3074 AND NOT dirty) FROM schema_migrations) AS schema_clean", {'identity_matches': 'bool', 'schema_clean': 'bool'})
    phase = "CASE WHEN kind='stage' AND name IN ('docreader','chunking','embedding','multimodal','postprocess') THEN name WHEN name='wiki' OR name LIKE 'wiki.%' THEN 'wiki' WHEN name LIKE 'wiki_page%' THEN 'wiki_page' ELSE 'other' END"
    codes = ','.join(("'" + x + "'" for x in ERRORS if x not in ('NONE', 'OTHER_CLOSED')))
    error = f"CASE WHEN COALESCE(error_code,'')='' THEN 'NONE' WHEN error_code IN ({codes}) THEN error_code ELSE 'OTHER_CLOSED' END"
    add('phase_summary', f"WITH x AS (SELECT kind,status,name,error_code,updated_at FROM knowledge_processing_spans WHERE knowledge_id={k} AND attempt={a} LIMIT 257) SELECT COUNT(*)::int AS span_count,COUNT(*)>256 AS cap_exceeded,COUNT(*) FILTER(WHERE status IN ('pending','running'))::int AS active_count,COUNT(*) FILTER(WHERE status IN ('pending','running') AND updated_at IS NULL)::int AS active_missing_time_count,COALESCE(MIN(updated_at) FILTER(WHERE status IN ('pending','running'))<now()-interval '48 hours',false) AS oldest_active_over48,COALESCE(MAX(updated_at)<now()-interval '48 hours',false) AS latest_any_over48,COALESCE((SELECT updated_at<now()-interval '48 hours' FROM knowledges WHERE id={k} AND tenant_id={t}),false) AS knowledge_over48,(SELECT updated_at IS NULL FROM knowledges WHERE id={k} AND tenant_id={t}) AS knowledge_time_missing,COALESCE(jsonb_agg(DISTINCT {phase}),'[]'::jsonb) AS phases,COALESCE(jsonb_agg(DISTINCT {error}),'[]'::jsonb) AS error_classes FROM x", {'span_count': 'int', 'cap_exceeded': 'bool', 'active_count': 'int', 'active_missing_time_count': 'int', 'oldest_active_over48': 'bool', 'latest_any_over48': 'bool', 'knowledge_over48': 'bool', 'knowledge_time_missing': 'bool', 'phases': 'phases', 'error_classes': 'errors'})
    add('durable_queue', f"WITH n0 AS (SELECT dedup_key,op FROM task_pending_ops WHERE tenant_id={t} AND scope='knowledge_base' AND scope_id={b} AND task_type='wiki:ingest' LIMIT 129),p0 AS (SELECT dedup_key,op FROM task_pending_ops WHERE tenant_id={t} AND scope='wiki_skipped_ops' AND scope_id={b} AND task_type='wiki:ingest' LIMIT 129),f AS (SELECT id FROM task_pending_ops WHERE tenant_id={t} AND scope='knowledge_base' AND scope_id={b} AND task_type='wiki:finalize' LIMIT 129),d0 AS (SELECT related_id,payload FROM task_dead_letters WHERE tenant_id={t} AND scope='knowledge_base' AND scope_id={b} AND task_type='wiki:ingest' LIMIT 129),l0 AS (SELECT related_id,payload FROM task_dead_letters WHERE tenant_id={t} AND scope='knowledge' AND scope_id={k} AND task_type='wiki:ingest' LIMIT 129),d AS (SELECT payload FROM d0 WHERE related_id={k} UNION ALL SELECT payload FROM l0 WHERE related_id IN ('',{k})) SELECT (SELECT COUNT(*) FROM n0 WHERE dedup_key={k} AND op='ingest')::int AS normal_sample_matches,(SELECT COUNT(*) FROM n0)>128 AS normal_probe_incomplete,(SELECT COUNT(*) FROM p0 WHERE dedup_key={k} AND op='ingest')::int AS parked_sample_matches,(SELECT COUNT(*) FROM p0)>128 AS parked_probe_incomplete,(SELECT COUNT(*) FROM f)::int AS kb_finalize_sample_count,(SELECT COUNT(*) FROM f)>128 AS finalize_probe_incomplete,(SELECT COUNT(*) FROM d WHERE payload->>'knowledge_id'={k} AND payload->>'op'='ingest' AND payload->>'attempt'={astr})::int AS sampled_exact_bound_archives,(SELECT COUNT(*) FROM d WHERE NOT COALESCE(payload->>'knowledge_id'={k} AND payload->>'op'='ingest' AND payload->>'attempt'={astr},false))::int AS sampled_unbound_or_legacy_archives,(SELECT COUNT(*) FROM d0)>128 OR (SELECT COUNT(*) FROM l0)>128 AS archive_probe_incomplete,(SELECT claimed_at IS NOT NULL FROM task_pending_ops WHERE id={o} AND tenant_id={t} AND scope='knowledge_base' AND scope_id={b} AND dedup_key={k} AND task_type='wiki:ingest' AND op='ingest') AS original_claim_present,(SELECT fail_count FROM task_pending_ops WHERE id={o} AND tenant_id={t} AND scope='knowledge_base' AND scope_id={b} AND dedup_key={k} AND task_type='wiki:ingest' AND op='ingest') AS original_fail_count", {'normal_sample_matches': 'int', 'normal_probe_incomplete': 'bool', 'parked_sample_matches': 'int', 'parked_probe_incomplete': 'bool', 'kb_finalize_sample_count': 'int', 'finalize_probe_incomplete': 'bool', 'sampled_exact_bound_archives': 'int', 'sampled_unbound_or_legacy_archives': 'int', 'archive_probe_incomplete': 'bool', 'original_claim_present': 'bool', 'original_fail_count': 'int'})
    fmt = '^[0-9]{4}-[0-9]{2}-[0-9]{2}T(0[0-9]|1[0-9]|2[0-3]):[0-5][0-9]:[0-5][0-9](\\.[0-9]{1,9})?(Z|[+-](0[0-9]|1[0-4]):[0-5][0-9])$'
    zero = '^0001-01-01T00:00:00(\\.0{1,9})?(Z|\\+00:00)$'
    add('block_delta', f"WITH x AS (SELECT op,payload FROM task_pending_ops WHERE tenant_id={t} AND scope='wiki_processing_state' AND scope_id={b} AND task_type='wiki:state' LIMIT 2),v AS (SELECT op,payload,jsonb_typeof(payload->'reason') rt,jsonb_typeof(payload->'dependency_fingerprint') ft,jsonb_typeof(payload->'retry_after') tt,payload->>'reason' reason,payload->>'dependency_fingerprint' fp,payload->>'retry_after' tm FROM x),z AS (SELECT *,tt='string' AND tm ~ '{fmt}' AND pg_input_is_valid(tm,'timestamptz') AS valid_time FROM v) SELECT (SELECT COUNT(*) FROM x)::int AS record_count,(SELECT COUNT(*)>1 FROM x) AS cap_exceeded,COALESCE((SELECT CASE WHEN op IN ('blocked','resolved') THEN op ELSE 'OTHER_CLOSED' END FROM z LIMIT 1),'ABSENT') AS record_state,COALESCE((SELECT CASE WHEN rt IS NULL THEN 'MISSING' WHEN rt='null' THEN 'NULL' WHEN rt<>'string' THEN 'WRONG_TYPE' WHEN reason='' THEN 'EMPTY' WHEN reason IN ('source_verification_required','verified_regeneration_required','strict_table_review_required','strict_table_configuration_required') THEN 'KNOWN' ELSE 'OTHER_CLOSED' END FROM z LIMIT 1),'NOT_PRESENT') AS reason_field_state,COALESCE((SELECT CASE WHEN reason='' THEN 'NONE' WHEN reason IN ('source_verification_required','verified_regeneration_required','strict_table_review_required','strict_table_configuration_required') THEN reason ELSE 'OTHER_CLOSED' END FROM z LIMIT 1),'NOT_PRESENT') AS reason,COALESCE((SELECT CASE WHEN ft IS NULL THEN 'MISSING' WHEN ft='null' THEN 'NULL' WHEN ft='string' AND fp='' THEN 'EMPTY' WHEN ft='string' AND fp ~ '^[0-9a-f]{{64}}$' THEN 'VALID' ELSE 'INVALID' END FROM z LIMIT 1),'NOT_PRESENT') AS fingerprint_class,COALESCE((SELECT CASE WHEN {str(prior_valid).lower()} AND ft='string' AND fp ~ '^[0-9a-f]{{64}}$' THEN CASE WHEN fp={fp} THEN 'SAME_VALID' ELSE 'DIFFERENT_VALID' END ELSE 'NOT_COMPARABLE' END FROM z LIMIT 1),'NOT_COMPARABLE') AS fingerprint_relation,COALESCE((SELECT CASE WHEN tt IS NULL THEN 'MISSING' WHEN tt='null' THEN 'NULL' WHEN tt='string' AND tm='' THEN 'EMPTY' WHEN valid_time AND tm ~ '{zero}' THEN 'ZERO' WHEN valid_time THEN 'VALID_NONZERO' ELSE 'INVALID' END FROM z LIMIT 1),'NOT_PRESENT') AS retry_time_class,COALESCE((SELECT CASE WHEN valid_time AND tm !~ '{zero}' THEN tm::timestamptz<=now() ELSE false END FROM z LIMIT 1),false) AS cooldown_elapsed", {'record_count': 'int', 'cap_exceeded': 'bool', 'record_state': 'block_state', 'reason_field_state': 'field_state', 'reason': 'reason', 'fingerprint_class': 'fingerprint', 'fingerprint_relation': 'relation', 'retry_time_class': 'time', 'cooldown_elapsed': 'bool'})
    add('index_probe', f"WITH x AS (SELECT status FROM chunks WHERE tenant_id={t} AND knowledge_id={k} AND deleted_at IS NULL ORDER BY is_enabled DESC LIMIT 129) SELECT COUNT(*)::int AS sampled_chunk_rows,COUNT(*)>128 AS probe_incomplete,CASE WHEN COUNT(*)=0 THEN 'NO_CHUNK_ROWS' WHEN bool_or(status=2) THEN 'PRESENT_MARKER' WHEN COUNT(*)>128 THEN 'NOT_PROVEN' ELSE 'NO_MARKER_IN_COMPLETE_PROBE' END AS indexed_marker_class FROM x", {'sampled_chunk_rows': 'int', 'probe_incomplete': 'bool', 'indexed_marker_class': 'index'})
    for q in queries:
        if q['name'] == 'block_delta':
            q['sql'] = normalized_time_sql(q['sql'])
    return {'position': position, 'queries': queries}

def receipt_bucket(outcome, body_complete, finished):
    if finished is None or outcome in ('outcome_unknown', 'response_incomplete'):
        return 'UNRESOLVED'
    if outcome == 'http_success' and body_complete is True:
        return 'COMPLETE_HTTP_NOT_COMMIT_PROOF'
    return 'OTHER_TERMINAL_NOT_REPLAY_AUTHORITY'

def page_bucket(deleted):
    return 'DELETED_NOT_CURRENT' if deleted else 'CURRENT_NOT_COMMIT_PROOF'

def normalized_time_sql(sql):
    oldfmt = '^[0-9]{4}-[0-9]{2}-[0-9]{2}T(0[0-9]|1[0-9]|2[0-3]):[0-5][0-9]:[0-5][0-9](\\.[0-9]{1,9})?(Z|[+-](0[0-9]|1[0-4]):[0-5][0-9])$'
    newfmt = oldfmt.replace('(0[0-9]|1[0-4])', '(0[0-9]|1[0-9]|2[0-3])')
    assert oldfmt in sql
    sql = sql.replace(oldfmt, newfmt)
    before = ",z AS (SELECT *,tt='string' AND tm ~ '"
    after = ",c AS (SELECT *,CASE WHEN left(tm,4)='0000' THEN replace('0001'||substr(tm,5,15),'T',' ')||' BC' ELSE replace(left(tm,19),'T',' ') END AS local_text,COALESCE(substring(tm from '\\.([0-9]{1,9})'),'') AS raw_fraction FROM v),z AS (SELECT *,tt='string' AND tm ~ '"
    assert before in sql
    sql = sql.replace(before, after)
    before = "pg_input_is_valid(tm,'timestamptz') AS valid_time FROM v)"
    after = "pg_input_is_valid(local_text,'timestamp') AS valid_time FROM c),n AS (SELECT *,CASE WHEN valid_time THEN EXTRACT(EPOCH FROM (local_text::timestamp-timestamp '0001-01-01'))-CASE WHEN right(tm,1)='Z' THEN 0 ELSE CASE WHEN substring(right(tm,6),1,1)='+' THEN 1 ELSE -1 END*(substring(right(tm,6),2,2)::int*3600+substring(right(tm,6),5,2)::int*60) END END AS utc_seconds FROM z)"
    assert before in sql
    sql = sql.replace(before, after)
    zero = '^0001-01-01T00:00:00(\\.0{1,9})?(Z|\\+00:00)$'
    exact = "(utc_seconds=0 AND raw_fraction ~ '^0*$')"
    assert "tm ~ '" + zero + "'" in sql
    sql = sql.replace("tm ~ '" + zero + "'", exact).replace("tm !~ '" + zero + "'", 'NOT ' + exact)
    sql = sql.replace('tm::timestamptz<=now()', "utc_seconds+CASE WHEN raw_fraction='' THEN 0 ELSE ('0.'||raw_fraction)::numeric END<=EXTRACT(EPOCH FROM ((now() AT TIME ZONE 'UTC')-timestamp '0001-01-01'))")
    sql = sql.replace('FROM z LIMIT 1', 'FROM n LIMIT 1')
    assert 'tm::timestamptz' not in sql and "tm ~ '^0001" not in sql
    return sql

def time_bucket(present, value):
    if not present:
        return 'MISSING'
    if value is None:
        return 'NULL'
    if not isinstance(value, str):
        return 'INVALID'
    if value == '':
        return 'EMPTY'
    m = re.fullmatch('([0-9]{4})-([0-9]{2})-([0-9]{2})T([0-9]{2}):([0-9]{2}):([0-9]{2})(?:\\.([0-9]{1,9}))?(Z|[+-][0-9]{2}:[0-9]{2})', value)
    if not m:
        return 'INVALID'
    (y, mo, d, h, mi, se) = map(int, m.groups()[:6])
    frac = m[7] or ''
    zone = m[8]
    leap = y % 4 == 0 and (y % 100 != 0 or y % 400 == 0)
    lengths = (31, 29 if leap else 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31)
    if not (1 <= mo <= 12 and 1 <= d <= lengths[mo - 1] and (h <= 23) and (mi <= 59) and (se <= 59)):
        return 'INVALID'
    offset = 0
    if zone != 'Z':
        (oh, om) = (int(zone[1:3]), int(zone[4:6]))
        if oh > 23 or om > 59:
            return 'INVALID'
        offset = (oh * 3600 + om * 60) * (1 if zone[0] == '+' else -1)
    days = 365 * (y - 1) + (y - 1) // 4 - (y - 1) // 100 + (y - 1) // 400 + sum(lengths[:mo - 1]) + d - 1
    utc_seconds = days * 86400 + h * 3600 + mi * 60 + se - offset
    nanos = int(frac.ljust(9, '0') or '0')
    return 'ZERO' if utc_seconds == 0 and nanos == 0 else 'VALID_NONZERO'
