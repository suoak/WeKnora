"""Standalone synthetic Linux/Docker test; never loads a private entry or DSN."""
from pathlib import Path
import os, sys, subprocess, json, time, re, selectors, hashlib
from query_plan import make_plan, receipt_bucket, page_bucket, time_bucket
from collection import collect
ROOT = Path(__file__).resolve().parent
IMAGE = 'docker.io/library/postgres@sha256:3a69b9de644363f30110fbaa78b9e3298ce71bb1aa9124c0b0ceb0a2602c3283'
CONFIG = 'sha256:144950fc417143e9cb6b561a4d141a9f582700f442d0713c722a3c39a3d5b5ff'
CID = None
STAGE = 'BOOT'
RESULT = {'native': 'NOT_COMPLETED', 'cases': [], 'cleanup_unconfirmed': 1}
LIMIT = time.monotonic() + 240

def demand(v):
    if not v:
        raise RuntimeError('CLOSED_NATIVE_FAILURE')

def cmd(args, input=None, timeout=20, allow_error=False):
    demand(time.monotonic() < LIMIT)
    r = subprocess.run(args, input=input, capture_output=True, timeout=timeout)
    if not allow_error:
        demand(r.returncode == 0)
    return r

def inside(args):
    return ['docker', 'exec', '-i', CID, 'env', '-i', 'PATH=/usr/local/bin:/usr/bin:/bin:/usr/lib/postgresql/17/bin', 'HOME=/tmp/empty-home', 'PGPASSFILE=/tmp/no-password-file', 'PGSERVICEFILE=/tmp/no-service-file'] + args

def psql_args(user):
    return ['psql', '-XqAt', '--no-password', '-v', 'ON_ERROR_STOP=1', '-v', 'VERBOSITY=sqlstate', '-h', '/var/run/postgresql', '-p', '55439', '-U', user, '-d', 'postgres']

def owner(sql, allow_error=False):
    return cmd(inside(psql_args('postgres')), sql.encode('utf-8', 'strict'), allow_error=allow_error)

class Client:
    access = {}

    def __init__(self):
        self.p = None
        self.pending = b''
        self.calls = 0
        self.closed_ok = False
        self.backend = None
        self.properties_confirmed = False
        self.catalog_queries = 0

    def runtime(self, end):
        return {}

    def open(self, end):
        self.p = subprocess.Popen(inside(psql_args('synthetic_reader')), stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE)

    def exchange(self, sql, end):
        self.calls += 1
        marker = ('SYNTHETIC_BOUNDARY_' + str(self.calls)).encode('utf-8', 'strict')
        self.p.stdin.write(sql.encode('utf-8', 'strict') + b'\n\\echo ' + marker + b'\n')
        self.p.stdin.flush()
        sel = selectors.DefaultSelector()
        sel.register(self.p.stdout, selectors.EVENT_READ, 'out')
        sel.register(self.p.stderr, selectors.EVENT_READ, 'err')
        data = self.pending
        self.pending = b''
        try:
            while time.monotonic() < end:
                for (key, _) in sel.select(max(0.001, end - time.monotonic())):
                    b = os.read(key.fileobj.fileno(), 65536)
                    demand(b and key.data != 'err')
                    data += b
                    demand(len(data) < 65536)
                    lines = data.split(b'\n')
                    if marker in lines:
                        i = lines.index(marker)
                        self.pending = b'\n'.join(lines[i + 1:])
                        return b'\n'.join(lines[:i]).decode('utf-8', 'strict')
                demand(self.p.poll() is None)
            raise RuntimeError('CLOSED_TIMEOUT')
        finally:
            sel.close()

    def execute(self, sql, end):
        if sql == 'COMMIT;':
            props = json.loads(self.exchange("SELECT json_build_object('ro',current_setting('transaction_read_only')='on','rr',current_setting('transaction_isolation')='repeatable read','backend',pg_backend_pid());", end))
            demand(props['ro'] and props['rr'] and (props['backend'] == self.backend))
            self.properties_confirmed = True
        demand(not self.exchange(sql, end).strip())
        if sql.startswith('BEGIN'):
            props = json.loads(self.exchange("SELECT json_build_object('ro',current_setting('transaction_read_only')='on','rr',current_setting('transaction_isolation')='repeatable read','backend',pg_backend_pid());", end))
            demand(props['ro'] and props['rr'])
            self.backend = props['backend']

    def start_source(self):
        pass

    def query(self, sql, end):
        self.catalog_queries += 1
        return json.loads(self.exchange(sql, end))

    def finish(self, end):
        self.p.stdin.write(b'\\q\n')
        self.p.stdin.flush()
        (a, b) = self.p.communicate(timeout=max(0.1, end - time.monotonic()))
        demand(self.p.returncode == 0 and (not a) and (not b) and (not self.pending))
        self.closed_ok = True

    def close(self, ok):
        if self.p and self.p.poll() is None:
            self.p.kill()
            self.p.communicate(timeout=5)

    def diagnostic_snapshot(self):
        return {'client_started': self.p is not None, 'query_and_command_boundaries': self.calls, 'finish_confirmed': self.closed_ok, 'database_readonly_rr_same_backend': self.properties_confirmed, 'catalog_queries': self.catalog_queries}

def catalog():
    return {'format': 'INCREMENT_V3', 'select_count': 20, 'plans': [make_plan(i, 1, 'synthetic-kb-' + str(i), 'synthetic-doc-' + str(i), i, 1, '') for i in range(1, 5)]}

def run_collection():
    c = Client()
    o = collect(c, catalog(), 'BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY;', ['SET LOCAL statement_timeout=8000;', 'SET LOCAL lock_timeout=2000;'], lambda _: None, lambda _: None, budget=60)
    return o

def case(name, ok):
    demand(ok)
    RESULT['cases'].append({'name': name, 'status': 'PASS'})

def reset_block(payload):
    owner("UPDATE task_pending_ops SET payload='" + json.dumps(payload).replace("'", "''") + "'::jsonb WHERE scope='wiki_processing_state' AND scope_id='synthetic-kb-1';")

def main():
    global CID, STAGE
    demand(sys.platform.startswith('linux'))
    demand(Path.cwd().resolve() == ROOT.resolve())
    demand(not os.environ.get('DOCKER_HOST'))
    demand(not os.environ.get('DOCKER_CONTEXT'))
    demand(Path(os.environ.get('DOCKER_CONFIG', '/invalid')).resolve() == (ROOT / 'docker').resolve())
    demand(Path(os.environ.get('HOME', '/invalid')).resolve() == (ROOT / 'home').resolve())
    demand(not (ROOT / 'docker/config.json').exists() and (not (ROOT / 'docker/contexts').exists()))
    marker = Path('NATIVE_ONCE')
    f = marker.open('x')
    f.write('synthetic-only no retry\n')
    f.flush()
    os.fsync(f.fileno())
    f.close()
    STAGE = 'IMAGE'
    im = json.loads(cmd(['docker', 'image', 'inspect', IMAGE]).stdout)[0]
    demand(im['Id'] == CONFIG and im['Os'] == 'linux' and (im['Architecture'] == 'amd64'))
    argv = ['docker', 'create', '--pull=never', '--platform=linux/amd64', '--network=none', '--ipc=private', '--cgroupns=private', '--read-only', '--cap-drop=ALL', '--security-opt=no-new-privileges', '--user=postgres', '--workdir=/', '--label', 'synthetic-increment-v3=1', '--pids-limit=64', '--memory=512m']
    tmpfs = {'/tmp': 'rw,exec,nosuid,nodev,size=64m,mode=1777', '/var/run/postgresql': 'rw,nosuid,nodev,size=16m,mode=1777', '/var/lib/postgresql/data': 'rw,nosuid,nodev,size=256m,mode=1777'}
    for (k, v) in tmpfs.items():
        argv += ['--tmpfs', k + ':' + v]
    argv += ['--entrypoint', '/bin/sleep', IMAGE, '600']
    Path('CREATION_STARTED').write_text('synthetic-only\n', encoding='utf-8')
    raw_cid = cmd(argv).stdout.decode('utf-8', 'strict').strip()
    demand(bool(re.fullmatch('[0-9a-f]{64}', raw_cid)))
    CID = raw_cid
    demand(bool(re.fullmatch('[0-9a-f]{64}', CID)))
    ledger = Path('OWNED_CONTAINER_ID').open('x')
    ledger.write(CID + '\n')
    ledger.flush()
    os.fsync(ledger.fileno())
    ledger.close()
    STAGE = 'DECLARED_ISOLATION'
    meta = json.loads(cmd(['docker', 'inspect', CID]).stdout)[0]
    h = meta['HostConfig']
    demand(h['NetworkMode'] == 'none' and h['ReadonlyRootfs'] is True and (h['Privileged'] is False) and (not h.get('Binds')) and (not h.get('Mounts')) and (not h.get('VolumesFrom')) and (not h.get('PortBindings')) and (h['Tmpfs'] == tmpfs) and all((x['Type'] == 'tmpfs' and x['Destination'] in tmpfs for x in meta['Mounts'])))
    cmd(['docker', 'start', CID])
    meta = json.loads(cmd(['docker', 'inspect', CID]).stdout)[0]
    demand(meta['Id'] == CID and meta['State']['Running'] and meta['HostConfig']['ReadonlyRootfs'])
    case('same_started_container_no_network_no_host_bind', True)
    STAGE = 'INIT'
    demand(cmd(inside(['id', '-u'])).stdout.strip() != b'0')
    status = cmd(inside(['cat', '/proc/self/status'])).stdout.decode('utf-8', 'strict')
    demand(int(re.search('^CapEff:\\s+([0-9a-f]+)', status, re.M)[1], 16) == 0 and re.search('^NoNewPrivs:\\s+1$', status, re.M))
    RESULT['effective_nonroot_zero_capabilities_no_new_privileges'] = True
    demand(b'17.9' in cmd(inside(['postgres', '--version'])).stdout)
    cmd(inside(['mkdir', '-p', '/tmp/empty-home']))
    cmd(inside(['initdb', '-D', '/var/lib/postgresql/data/cluster', '--auth-local=trust', '--auth-host=reject', '--no-instructions']), timeout=40)
    cmd(inside(['pg_ctl', '-D', '/var/lib/postgresql/data/cluster', '-o', "-k /var/run/postgresql -p 55439 -c listen_addresses=''", '-l', '/tmp/synthetic-pg.log', '-w', 'start']), timeout=40)
    STAGE = 'SCHEMA'
    owner((ROOT / 'fixture_schema.sql').read_text(encoding='utf-8'))
    owner((ROOT / 'fixture_seed.sql').read_text(encoding='utf-8'))
    STAGE = 'TWENTY_SELECTS'
    o = run_collection()
    demand(o['status'] == 'observed' and o['queries_completed'] == 20 and o['client_diagnostics']['finish_confirmed'])
    case('exact20_single_readonly_transaction', True)
    q = o['source_results'][0]['observations']
    case('queue_domain_and_task_type_disjoint', q['durable_queue']['normal_sample_matches'] == 1 and q['durable_queue']['parked_sample_matches'] == 1 and (q['durable_queue']['kb_finalize_sample_count'] == 0))
    case('ended_span_does_not_mask_old_running', q['phase_summary']['oldest_active_over48'] and (not q['phase_summary']['latest_any_over48']))
    case('missing_fingerprint_not_equal_empty', q['block_delta']['fingerprint_class'] == 'MISSING' and q['block_delta']['fingerprint_relation'] == 'NOT_COMPARABLE')
    case('exact_zero_not_cooldown', q['block_delta']['retry_time_class'] == 'ZERO' and (not q['block_delta']['cooldown_elapsed']))
    STAGE = 'SEQUENCE_AND_DATABASE_PROPERTIES'
    red = owner('CREATE TEMP TABLE synthetic_sequence_red(id BIGSERIAL PRIMARY KEY); INSERT INTO synthetic_sequence_red(id) VALUES(1); INSERT INTO synthetic_sequence_red DEFAULT VALUES;', allow_error=True)
    case('v2_sequence_collision_sqlstate23505', red.returncode != 0 and b'23505' in red.stderr)
    seq = json.loads(owner("SELECT json_build_object('fixed',(SELECT count(*)=4 FROM task_pending_ops WHERE id IN (1,2,3,4)),'first_default',(SELECT min(id)=5 FROM task_pending_ops WHERE id NOT IN (1,2,3,4))); ").stdout)
    case('fixed_ops1to4_default_begins5', seq['fixed'] and seq['first_default'])
    case('database_readonly_rr_same_backend', o['client_diagnostics']['database_readonly_rr_same_backend'] and o['client_diagnostics']['catalog_queries'] == 20)
    STAGE = 'TIME_COUNTEREXAMPLES'
    for (name, value, wanted) in [('malformed_year_one', '0001-bad', 'stopped'), ('invalid_calendar', '2026-02-30T00:00:00Z', 'stopped'), ('valid_nonzero_year_one', '0001-10-05T00:00:00Z', 'observed')]:
        reset_block({'reason': '', 'retry_after': value})
        z = run_collection()
        case(name, z['status'] == wanted and (wanted != 'stopped' or z['reason'] == 'INVALID_TIME_METADATA'))
    reset_block({'reason': '', 'retry_after': '0001-01-01T00:00:00Z'})
    STAGE = 'IDENTITY_COUNTEREXAMPLES'
    for (name, change, restore) in [('wrong_domain', "scope='wrong'", "scope='knowledge_base'"), ('wrong_payload', "payload='{}'", 'payload=\'{"knowledge_id":"synthetic-doc-1","op":"ingest","attempt":1}\'')]:
        owner('UPDATE task_pending_ops SET ' + change + ' WHERE id=1;')
        z = run_collection()
        case(name, z['reason'] == 'SCOPE_OR_SCHEMA_DRIFT' and z['queries_completed'] == 0)
        owner('UPDATE task_pending_ops SET ' + restore + ' WHERE id=1;')
    STAGE = 'GO_ZERO_TIME_EQUIVALENCE'
    for (name, value, want) in [('offset_equivalent_zero', '0001-01-01T01:00:00+01:00', 'ZERO'), ('offset_minute_equivalent_zero', '0001-01-01T00:30:00+00:30', 'ZERO'), ('zero_nine_fraction_digits', '0001-01-01T01:00:00.000000000+01:00', 'ZERO'), ('nonzero1ns_not_pg_rounded', '0001-01-01T00:00:00.000000001Z', 'VALID_NONZERO'), ('offset_nonzero1ns', '0001-01-01T01:00:00.000000001+01:00', 'VALID_NONZERO'), ('cross_day_nonzero', '0001-01-02T00:30:00+01:00', 'VALID_NONZERO'), ('utc_before_year1_nonzero', '0001-01-01T00:00:00+01:00', 'VALID_NONZERO'), ('year0_cross_day_zero', '0000-12-31T23:00:00-01:00', 'ZERO'), ('max_offset_zero', '0001-01-01T23:59:00+23:59', 'ZERO'), ('invalid_offset24', '0001-01-01T00:00:00+24:00', 'INVALID'), ('invalid_calendar_year0', '0000-02-30T00:00:00Z', 'INVALID')]:
        reset_block({'reason': '', 'retry_after': value})
        z = run_collection()
        expected_status = 'stopped' if want == 'INVALID' else 'observed'
        demand(time_bucket(True, value) == want)
        case(name, z['status'] == expected_status and (z.get('reason') == 'INVALID_TIME_METADATA' if want == 'INVALID' else z['source_results'][0]['observations']['block_delta']['retry_time_class'] == want))
    reset_block({'reason': '', 'retry_after': '0001-01-01T00:00:00Z'})
    STAGE = 'ADDITIONAL_NEGATIVES'
    for (name, change, restore) in [('wrong_tenant', 'tenant_id=2', 'tenant_id=1'), ('wrong_kb', "scope_id='synthetic-other'", "scope_id='synthetic-kb-1'"), ('wrong_source_key', "dedup_key='synthetic-other'", "dedup_key='synthetic-doc-1'")]:
        owner('UPDATE task_pending_ops SET ' + change + ' WHERE id=1;')
        z = run_collection()
        case(name, z.get('reason') == 'SCOPE_OR_SCHEMA_DRIFT')
        owner('UPDATE task_pending_ops SET ' + restore + ' WHERE id=1;')
    owner("INSERT INTO knowledge_processing_spans(knowledge_id,attempt,span_id,name,kind,status) VALUES('synthetic-doc-1',2,'new-attempt','parse','root','running');")
    z = run_collection()
    case('new_attempt_refused', z.get('reason') == 'SCOPE_OR_SCHEMA_DRIFT')
    owner("DELETE FROM knowledge_processing_spans WHERE knowledge_id='synthetic-doc-1' AND attempt=2;")
    for (name, payload, want) in [('missing_time', {}, 'MISSING'), ('null_time', {'retry_after': None}, 'NULL'), ('empty_time', {'retry_after': ''}, 'EMPTY')]:
        reset_block(payload)
        z = run_collection()
        case(name, z['status'] == 'observed' and z['source_results'][0]['observations']['block_delta']['retry_time_class'] == want)
    reset_block({'reason': '', 'retry_after': '0001-01-01T00:00:00Z'})
    owner("INSERT INTO task_pending_ops(tenant_id,task_type,scope,scope_id,op,payload) VALUES(1,'wiki:state','wiki_processing_state','synthetic-kb-1','blocked','{}');")
    z = run_collection()
    case('duplicate_block_refused', z.get('reason') == 'CAP_OR_DUPLICATE')
    owner("DELETE FROM task_pending_ops WHERE task_type='wiki:state' AND scope_id='synthetic-kb-1' AND op='blocked';")
    owner("INSERT INTO knowledge_processing_spans(knowledge_id,attempt,span_id,name,kind,status) SELECT 'synthetic-doc-1',1,'synthetic-cap-'||g,'wiki','subspan','done' FROM generate_series(1,257) g;")
    z = run_collection()
    case('span_cap_refused', z.get('reason') == 'CAP_OR_DUPLICATE')
    owner("DELETE FROM knowledge_processing_spans WHERE span_id LIKE 'synthetic-cap-%';")
    bad = owner("INSERT INTO knowledge_processing_spans(knowledge_id,attempt,span_id,name,kind,status,updated_at) VALUES('synthetic-doc-1',1,'invalid-null','wiki','subspan','running',NULL);", allow_error=True)
    case('missing_active_time_rejected_by_actual_ddl', bad.returncode != 0 and b'23502' in bad.stderr)
    STAGE = 'FIELD_CLASS_COUNTEREXAMPLES'
    for (payload, want) in [({}, 'MISSING'), ({'dependency_fingerprint': None}, 'NULL'), ({'dependency_fingerprint': ''}, 'EMPTY')]:
        reset_block(payload)
        z = run_collection()
        row = z['source_results'][0]['observations']['block_delta']
        demand(row['fingerprint_class'] == want and row['fingerprint_relation'] == 'NOT_COMPARABLE')
    case('fingerprint_missing_null_empty_distinct', True)
    for (val, want) in [('a' * 64, 'SAME_VALID'), ('b' * 64, 'DIFFERENT_VALID')]:
        reset_block({'reason': '', 'dependency_fingerprint': val})
        sql = make_plan(1, 1, 'synthetic-kb-1', 'synthetic-doc-1', 1, 1, 'a' * 64)['queries'][3]['sql']
        row = json.loads(owner('SET ROLE synthetic_reader; BEGIN READ ONLY;' + sql + 'COMMIT;').stdout)[0]
        demand(row['fingerprint_relation'] == want)
    case('fingerprint_only_valid_values_comparable', True)
    reset_block({'reason': '', 'retry_after': '0001-01-01T00:00:00Z'})
    owner("UPDATE knowledges SET updated_at=NULL WHERE id='synthetic-doc-1';")
    z = run_collection()
    case('knowledge_time_missing_not_fresh', z['source_results'][0]['observations']['phase_summary']['knowledge_time_missing'])
    owner("UPDATE knowledges SET updated_at=now()-interval '80 hours' WHERE id='synthetic-doc-1';")
    owner("UPDATE knowledge_processing_spans SET status='done' WHERE knowledge_id='synthetic-doc-1' AND span_id='old-running';")
    z = run_collection()
    row = z['source_results'][0]['observations']['phase_summary']
    case('no_active_not_fresh_active', row['active_count'] == 0 and (not row['oldest_active_over48']))
    owner("UPDATE knowledge_processing_spans SET status='running' WHERE knowledge_id='synthetic-doc-1' AND span_id='old-running';")
    STAGE = 'RECEIPT_SOFT_DELETE'
    z = json.loads(owner("SELECT json_build_object('old_overlap',outcome='http_success' AND body_complete AND response_received_at IS NULL) FROM physical_model_calls;").stdout)
    case('ddl_allows_old_receipt_overlap', z['old_overlap'] is True)
    case('new_receipt_class_disjoint', receipt_bucket('http_success', True, None) == 'UNRESOLVED')
    deleted = owner("SELECT deleted_at IS NOT NULL FROM wiki_pages WHERE id='deleted-synthetic-page';").stdout.strip() == b't'
    case('deleted_page_not_current_proof', deleted and page_bucket(deleted) == 'DELETED_NOT_CURRENT')
    case('unsafe_receipt_page_scans_removed', all((not any((t in x['sql'] for t in ('wiki_pages', 'physical_model_calls', 'wiki_generation_checkpoints'))) for p in catalog()['plans'] for x in p['queries'])))
    STAGE = 'ROLE_READONLY'
    r = owner('SET ROLE synthetic_reader; UPDATE task_pending_ops SET fail_count=0 WHERE id=1;', allow_error=True)
    case('reader_write_refused', r.returncode != 0 and b'42501' in r.stderr)
    STAGE = 'SCHEMA_SENTINEL_ARCHIVE_COUNTEREXAMPLES'
    owner('UPDATE schema_migrations SET version=3075;')
    z = run_collection()
    case('schema3075_refused', z.get('reason') == 'SCOPE_OR_SCHEMA_DRIFT' and z['queries_completed'] == 0)
    owner('UPDATE schema_migrations SET version=3074;')
    owner("INSERT INTO knowledge_processing_spans(knowledge_id,attempt,span_id,name,kind,status) SELECT 'synthetic-doc-1',1,'v3-bound-'||g,'wiki','subspan','done' FROM generate_series(1,254) g;")
    z = run_collection()
    case('span256_allowed', z['status'] == 'observed' and z['source_results'][0]['observations']['phase_summary']['span_count'] == 256)
    owner("INSERT INTO knowledge_processing_spans(knowledge_id,attempt,span_id,name,kind,status) VALUES('synthetic-doc-1',1,'v3-bound-255','wiki','subspan','done');")
    z = run_collection()
    case('span257_refused', z.get('reason') == 'CAP_OR_DUPLICATE')
    owner("DELETE FROM knowledge_processing_spans WHERE span_id LIKE 'v3-bound-%';")
    owner("INSERT INTO chunks(id,tenant_id,knowledge_id,knowledge_base_id,content,chunk_index,start_at,end_at,status) SELECT 'v3-bound-'||g,1,'synthetic-doc-1','synthetic-kb-1','synthetic',g,0,1,0 FROM generate_series(1,128) g;")
    z = run_collection()
    a = z['source_results'][0]['observations']['index_probe']
    case('chunk128_complete', a['sampled_chunk_rows'] == 128 and (not a['probe_incomplete']))
    owner("INSERT INTO chunks(id,tenant_id,knowledge_id,knowledge_base_id,content,chunk_index,start_at,end_at,status) VALUES('v3-bound-129',1,'synthetic-doc-1','synthetic-kb-1','synthetic',129,0,1,0);")
    z = run_collection()
    a = z['source_results'][0]['observations']['index_probe']
    case('chunk129_absence_unproven', a['probe_incomplete'] and a['indexed_marker_class'] == 'NOT_PROVEN')
    owner("UPDATE chunks SET status=2 WHERE id LIKE 'v3-bound-%';")
    z = run_collection()
    case('chunk_marker_present_in_incomplete_probe', z['source_results'][0]['observations']['index_probe']['indexed_marker_class'] == 'PRESENT_MARKER')
    owner("DELETE FROM chunks WHERE id LIKE 'v3-bound-%';")
    owner("INSERT INTO chunks(id,tenant_id,knowledge_id,knowledge_base_id,content,chunk_index,start_at,end_at,status,deleted_at) VALUES('v3-cross-tenant',2,'synthetic-doc-1','synthetic-kb-1','synthetic',1,0,1,2,NULL),('v3-deleted',1,'synthetic-doc-1','synthetic-kb-1','synthetic',1,0,1,2,now());")
    z = run_collection()
    case('chunk_cross_tenant_and_soft_delete_excluded', z['source_results'][0]['observations']['index_probe']['sampled_chunk_rows'] == 0)
    owner('INSERT INTO task_dead_letters(tenant_id,task_type,scope,scope_id,related_id,payload,fail_count) VALUES(1,\'wiki:ingest\',\'knowledge_base\',\'synthetic-kb-1\',\'synthetic-doc-1\',\'{"knowledge_id":"synthetic-doc-1","op":"ingest","attempt":1}\',6),(1,\'wiki:ingest\',\'knowledge\',\'synthetic-doc-1\',\'synthetic-doc-1\',\'{"knowledge_id":"synthetic-doc-1","op":"ingest","attempt":1}\',6),(1,\'wiki:ingest\',\'knowledge_base\',\'synthetic-kb-1\',\'synthetic-doc-1\',\'{"knowledge_id":"synthetic-doc-1","op":"ingest","attempt":2}\',6),(1,\'wiki:ingest\',\'knowledge_base\',\'synthetic-kb-1\',\'synthetic-doc-1\',\'{}\',6);')
    owner("INSERT INTO task_dead_letters(tenant_id,task_type,scope,scope_id,related_id,payload,fail_count) VALUES(1,'wiki:ingest','knowledge_base','synthetic-kb-1','synthetic-doc-1',jsonb_build_object('knowledge_id','synthetic-doc-1','op','retract','attempt',1),6),(2,'wiki:ingest','knowledge_base','synthetic-kb-1','synthetic-doc-1','{}',6),(1,'other-task','knowledge_base','synthetic-kb-1','synthetic-doc-1','{}',6),(1,'wiki:ingest','wrong-domain','synthetic-kb-1','synthetic-doc-1','{}',6);")
    z = run_collection()
    a = z['source_results'][0]['observations']['durable_queue']
    case('archives_two_domains_exact_vs_unbound', a['sampled_exact_bound_archives'] == 2 and a['sampled_unbound_or_legacy_archives'] == 3 and (not a['archive_probe_incomplete']))
    r = owner('BEGIN READ ONLY; UPDATE task_pending_ops SET fail_count=0 WHERE id=1;', allow_error=True)
    case('owner_readonly_sqlstate25006', r.returncode != 0 and b'25006' in r.stderr)
    STAGE = 'HIGH_CARDINALITY'
    owner("INSERT INTO knowledge_processing_spans(knowledge_id,attempt,span_id,name,kind,status) SELECT 'v3-bg-'||g,1,'background','parse','root','done' FROM generate_series(1,10000) g;")
    owner("INSERT INTO knowledges(id,tenant_id,knowledge_base_id,type,title,source,parse_status) SELECT 'v3-bg-doc-'||g,CASE WHEN g%2=0 THEN 1 ELSE 2 END,'synthetic-bg-kb','file','synthetic','synthetic','completed' FROM generate_series(1,10000) g;")
    owner("INSERT INTO task_pending_ops(tenant_id,task_type,scope,scope_id,op,dedup_key) SELECT CASE WHEN g%2=0 THEN 1 ELSE 2 END,'wiki:ingest','wiki_skipped_ops','synthetic-kb-1','ingest','v3-other-'||g FROM generate_series(1,10000) g;")
    owner("INSERT INTO task_dead_letters(tenant_id,task_type,scope,scope_id,related_id,payload,fail_count) SELECT 1,'wiki:ingest','knowledge_base','synthetic-kb-1','v3-other-'||g,'{}',1 FROM generate_series(1,10000) g;")
    owner("INSERT INTO chunks(id,tenant_id,knowledge_id,knowledge_base_id,content,chunk_index,start_at,end_at,status) SELECT 'v3-high-'||g,CASE WHEN g%2=0 THEN 1 ELSE 2 END,CASE WHEN g%10=0 THEN 'synthetic-doc-1' ELSE 'v3-other-'||g END,'synthetic-kb-1','synthetic',g,0,1,g%3 FROM generate_series(1,10000) g;")
    owner("INSERT INTO task_pending_ops(tenant_id,task_type,scope,scope_id,op,dedup_key) SELECT 1,'wiki:ingest','knowledge_base','synthetic-kb-1','ingest','synthetic-other-'||g FROM generate_series(1,10000) g;")
    owner('ANALYZE;')
    high = run_collection()
    demand(high['status'] == 'observed')
    case('scope_probe_incomplete_not_absence', high['source_results'][0]['observations']['durable_queue']['normal_probe_incomplete'])
    STAGE = 'EXPLAIN_READER_SAME_SETTINGS'
    plans = []
    all_started = time.monotonic()
    for p in catalog()['plans']:
        for x in p['queries']:
            script = 'SET ROLE synthetic_reader; BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY; SET LOCAL statement_timeout=8000; SET LOCAL lock_timeout=2000; EXPLAIN (ANALYZE,BUFFERS,FORMAT JSON) ' + x['sql'] + 'COMMIT;'
            result = json.loads(owner(script).stdout)[0]
            ns = []

            def walk(n):
                ns.append(n)
                for child in n.get('Plans', []):
                    walk(child)
            walk(result['Plan'])
            root = result['Plan']
            rows = sum(((n.get('Actual Rows', 0) + n.get('Rows Removed by Filter', 0) + n.get('Rows Removed by Index Recheck', 0)) * n.get('Actual Loops', 1) for n in ns))
            indexes = sum((n['Node Type'] in ('Index Scan', 'Index Only Scan', 'Bitmap Index Scan') for n in ns))
            demand(result['Execution Time'] < 2000 and rows < 250000 and (indexes > 0) and (root.get('Shared Read Blocks', 0) < 50000) and (root.get('Shared Hit Blocks', 0) < 100000) and (root.get('Temp Read Blocks', 0) == 0) and (root.get('Temp Written Blocks', 0) == 0))
            plans.append({'position': p['position'], 'query_class': x['name'], 'execution_ms': result['Execution Time'], 'node_row_visits': rows, 'index_nodes': indexes, 'rows_removed_by_index_recheck': sum((n.get('Rows Removed by Index Recheck', 0) * n.get('Actual Loops', 1) for n in ns)), 'shared_read_blocks': root.get('Shared Read Blocks', 0), 'shared_hit_blocks': root.get('Shared Hit Blocks', 0), 'temp_blocks': root.get('Temp Read Blocks', 0) + root.get('Temp Written Blocks', 0), 'reader_and_same_settings': True})
    RESULT['cost_observations'] = plans
    RESULT['cost_total_wall_seconds'] = time.monotonic() - all_started
    demand(len(plans) == 20 and sum((p['execution_ms'] for p in plans)) < 30000 and (RESULT['cost_total_wall_seconds'] < 60))
    case('all20_explain_within_synthetic_budget', True)
    case('reader_plan_paths_buffers_and_total_budget', True)
    expected = json.loads((ROOT / 'NATIVE_EXPECTATIONS.json').read_text(encoding='utf-8'))
    names = [c['name'] for c in RESULT['cases']]
    demand(len(names) == len(set(names)) and set(names) == set(expected))
    RESULT['native'] = 'PASS'
    RESULT['image_manifest'] = IMAGE
    RESULT['image_config'] = CONFIG
if __name__ == '__main__':
    try:
        main()
    except Exception:
        RESULT['native'] = 'FAIL'
        RESULT['failure_stage'] = STAGE
    finally:
        if CID:
            try:
                r = subprocess.run(['docker', 'rm', '-f', CID], capture_output=True, timeout=30)
                z = subprocess.run(['docker', 'ps', '-a', '--no-trunc', '--filter', 'id=' + CID, '--format', '{{.ID}}'], capture_output=True, timeout=15)
                RESULT['cleanup_unconfirmed'] = int(not (r.returncode == 0 and z.returncode == 0 and (not z.stdout.strip())))
            except Exception:
                RESULT['cleanup_unconfirmed'] = 1
        if RESULT['cleanup_unconfirmed']:
            RESULT['native'] = 'FAIL'
        Path('NATIVE-RESULT.json').write_text(json.dumps(RESULT, indent=2) + '\n', encoding='utf-8')
        print(json.dumps(RESULT))
        sys.exit(0 if RESULT['native'] == 'PASS' else 1)
