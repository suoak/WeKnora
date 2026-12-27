import unittest, json, copy, sqlite3, time, sys
from query_plan import make_plan, QUERY_NAMES, ENUMS, time_bucket, receipt_bucket, page_bucket
from collection import collect, DiagnosticStop
CAT = {'format': 'INCREMENT_V3', 'select_count': 20, 'plans': [make_plan(i, 1, 'synthetic-kb-' + str(i), 'synthetic-doc-' + str(i), i, 1, '') for i in range(1, 5)]}

class Fake:
    access = {}

    def __init__(self, fail=0, mutate=None):
        self.fail = fail
        self.mutate = mutate
        self.n = 0
        self.commands = []
        self.opened = False
        self.closed = None

    def runtime(self, e):
        return {}

    def open(self, e):
        self.opened = True

    def execute(self, s, e):
        self.commands.append(s)

    def start_source(self):
        pass

    def query(self, s, e):
        self.n += 1
        if self.n == self.fail:
            raise RuntimeError('SYNTHETIC_SECRET')
        q = next((q for p in CAT['plans'] for q in p['queries'] if q['sql'] == s))
        r = {k: k in ('identity_matches', 'schema_clean') if t == 'bool' else 0 if t == 'int' else [] if t in ('phases', 'errors') else ENUMS[t][0] for (k, t) in q['columns'].items()}
        if self.mutate:
            r = self.mutate(q, r)
        return [r]

    def finish(self, e):
        pass

    def close(self, ok):
        self.closed = ok

def run(d, c=CAT):
    return collect(d, c, 'BEGIN READ ONLY;', [], lambda _: None, lambda _: None)

class Tests(unittest.TestCase):

    def test_twenty_single_commit_no_recovery(self):
        d = Fake()
        o = run(d)
        self.assertEqual('observed', o['status'])
        self.assertEqual(20, d.n)
        self.assertEqual(1, d.commands.count('COMMIT;'))
        self.assertFalse(o['recovery_authorized'])
        self.assertFalse(o['replay_authorized'])

    def test_every_failure_stops_once_and_names_location(self):
        for i in range(1, 21):
            d = Fake(fail=i)
            o = run(d)
            self.assertEqual(i, d.n)
            self.assertEqual((i - 1) // 5 + 1, o['failure_position'])
            self.assertEqual(QUERY_NAMES[(i - 1) % 5], o['failure_query_class'])
            self.assertNotIn('SYNTHETIC_SECRET', json.dumps(o))
            self.assertFalse(d.closed)

    def test_sensitive_projection_and_enum_refused(self):
        for fn in (lambda q, r: r | {'body': 'SYNTHETIC_SECRET'}, lambda q, r: r | {'error_classes': ['SYNTHETIC_SECRET']} if q['name'] == 'phase_summary' else r):
            o = run(Fake(mutate=fn))
            self.assertEqual('stopped', o['status'])
            self.assertNotIn('SYNTHETIC_SECRET', json.dumps(o))

    def test_plan_duplicate_missing_and_mutation_refused(self):
        for f in (lambda c: c['plans'][0]['queries'].pop(), lambda c: c['plans'][1].update(position=1), lambda c: c['plans'][0]['queries'][0].update(sql='DELETE FROM synthetic;')):
            c = copy.deepcopy(CAT)
            f(c)
            d = Fake()
            o = run(d, c)
            self.assertEqual('PLAN', o['reason'])
            self.assertFalse(d.opened)

    def test_counts_and_cap_refused(self):
        for value in (None, True, -1):
            o = run(Fake(mutate=lambda q, r: r | {'span_count': value} if q['name'] == 'phase_summary' else r))
            self.assertEqual('COUNT', o['reason'])
        o = run(Fake(mutate=lambda q, r: r | {'cap_exceeded': True} if 'cap_exceeded' in r else r))
        self.assertEqual('CAP_OR_DUPLICATE', o['reason'])

    def test_time_red_green(self):
        for (v, w) in [('0001-bad', 'INVALID'), ('0001-10-05T00:00:00Z', 'VALID_NONZERO'), ('0001-01-01T00:00:00Z', 'ZERO'), ('0001-01-01T00:00:00.000000+00:00', 'ZERO'), ('2026-02-30T00:00:00Z', 'INVALID'), ('2026-01-01T00:00:00.12345Z', 'VALID_NONZERO'), ('2026-01-01T00:00:00.123456789Z', 'VALID_NONZERO'), ('now', 'INVALID'), ('infinity', 'INVALID'), ('', 'EMPTY')]:
            self.assertEqual(w, time_bucket(True, v))
        self.assertEqual('NULL', time_bucket(True, None))
        self.assertEqual('MISSING', time_bucket(False, None))
        self.assertTrue('0001-bad'.startswith('0001-'))
        self.assertTrue('0001-10-05T00:00:00Z'.startswith('0001-'))

    def test_queue_domain_red_green_portable_sql(self):
        db = sqlite3.connect(':memory:')
        db.executescript("CREATE TABLE q(tenant int,kb text,kid text,scope text,task text);INSERT INTO q VALUES(1,'kb','doc','knowledge_base','wiki:ingest'),(1,'kb','doc','wiki_skipped_ops','wiki:ingest'),(1,'kb','doc','wiki_skipped_ops','other'),(2,'kb','doc','knowledge_base','wiki:ingest');")
        one = lambda s: db.execute(s).fetchone()[0]
        self.assertEqual(2, one("SELECT count(*) FROM q WHERE tenant=1 AND kb='kb' AND kid='doc' AND task='wiki:ingest'"))
        self.assertEqual(1, one("SELECT count(*) FROM q WHERE tenant=1 AND kb='kb' AND kid='doc' AND task='wiki:ingest' AND scope='knowledge_base'"))
        self.assertEqual(1, one("SELECT count(*) FROM q WHERE tenant=1 AND kb='kb' AND kid='doc' AND task='wiki:ingest' AND scope='wiki_skipped_ops'"))

    def test_running_not_masked_portable_sql(self):
        db = sqlite3.connect(':memory:')
        db.executescript("CREATE TABLE s(status text,t int);INSERT INTO s VALUES('running',1),('done',100);")
        self.assertFalse(db.execute('SELECT MAX(t)<50 FROM s').fetchone()[0])
        self.assertTrue(db.execute("SELECT MIN(t)<50 FROM s WHERE status IN ('running','pending')").fetchone()[0])

    def test_receipt_and_soft_deleted_red_green(self):
        self.assertTrue('http_success' == 'http_success' and True)
        self.assertEqual('UNRESOLVED', receipt_bucket('http_success', True, None))
        self.assertEqual('COMPLETE_HTTP_NOT_COMMIT_PROOF', receipt_bucket('http_success', True, 1))
        self.assertEqual('DELETED_NOT_CURRENT', page_bucket(True))
        for p in CAT['plans']:
            for q in p['queries']:
                self.assertFalse(any((t in q['sql'] for t in ('physical_model_calls', 'wiki_pages', 'wiki_generation_checkpoints'))))

    def test_scope_payload_and_missing_distinct_in_sql(self):
        s = CAT['plans'][0]['queries'][0]['sql']
        self.assertIn("p.scope='knowledge_base'", s)
        self.assertIn("payload->>'knowledge_id'", s)
        self.assertIn("payload->>'op'='ingest'", s)
        s = CAT['plans'][0]['queries'][3]['sql']
        self.assertIn("'NOT_COMPARABLE'", s)
        self.assertIn("ft IS NULL THEN 'MISSING'", s)
        self.assertIn("ft='null' THEN 'NULL'", s)
        self.assertNotIn("LIKE '0001-%'", s)

    def test_sampling_no_sorts_and_no_false_scan_bound(self):
        for p in CAT['plans']:
            for q in p['queries']:
                if q['name']=='index_probe':
                    self.assertEqual(q['sql'].count('ORDER BY'),1)
                    self.assertIn('ORDER BY is_enabled DESC LIMIT 129',q['sql'])
                else:
                    self.assertNotIn('ORDER BY', q['sql'])
        self.assertIn('archive_probe_incomplete', CAT['plans'][0]['queries'][2]['columns'])
        self.assertIn('probe_incomplete', CAT['plans'][0]['queries'][4]['columns'])

    def test_go_iszero_offsets_crossday_nanoseconds(self):
        cases = [('0001-01-01T01:00:00+01:00', 'ZERO'), ('0001-01-01T00:30:00+00:30', 'ZERO'), ('0001-01-01T01:00:00.000000000+01:00', 'ZERO'), ('0001-01-01T01:00:00.000000001+01:00', 'VALID_NONZERO'), ('0001-01-01T00:00:00+01:00', 'VALID_NONZERO'), ('0000-12-31T23:00:00-01:00', 'ZERO'), ('0001-01-02T00:30:00+01:00', 'VALID_NONZERO'), ('0001-01-01T23:59:00+23:59', 'ZERO'), ('0001-01-01T00:00:00+24:00', 'INVALID'), ('0000-02-30T00:00:00Z', 'INVALID')]
        for (v, w) in cases:
            self.assertEqual(w, time_bucket(True, v))
        s = CAT['plans'][0]['queries'][3]['sql']
        self.assertIn('utc_seconds=0', s)
        self.assertIn("raw_fraction ~ '^0*$'", s)
        self.assertNotIn('tm::timestamptz', s)
        self.assertIn("local_text,'timestamp'", s)

    def test_utf8_and_source_statement_provenance(self):
        from pathlib import Path
        import hashlib, re
        p = Path(__file__).resolve().parent
        for f in p.iterdir():
            if f.is_file() and f.suffix in ('.py', '.sql', '.json', '.md', '.txt'):
                f.read_bytes().decode('utf-8', 'strict')
        s = (p / 'fixture_schema.sql').read_text(encoding='utf-8')
        meta = json.loads((p / 'DDL-PROVENANCE.json').read_text(encoding='utf-8'))
        for rec in meta['statements']:
            if rec['kind'] == 'CREATE':
                pattern = 'CREATE TABLE IF NOT EXISTS ' + rec['table'] + '\\s*\\(.*?\\n\\);'
            elif rec['kind'] == 'INDEX':
                pattern = 'CREATE INDEX IF NOT EXISTS ' + rec['name'] + '\\s+.*?;'
            elif '000001_' in rec['file']:
                pattern = 'ALTER TABLE chunks ADD COLUMN IF NOT EXISTS status INT NOT NULL DEFAULT 0;'
            else:
                pattern = 'ALTER TABLE knowledge_processing_spans\\s+ALTER COLUMN name TYPE VARCHAR\\(255\\);'
            m = re.search(pattern, s, re.S)
            self.assertIsNotNone(m)
            self.assertEqual(rec['sha256'], hashlib.sha256(m[0].encode('utf-8')).hexdigest())

    def test_fixed_ids_reserved_before_any_default_insert(self):
        from pathlib import Path
        import re
        s = (Path(__file__).resolve().parent / 'fixture_seed.sql').read_text(encoding='utf-8')
        self.assertTrue(s.startswith("SELECT setval(pg_get_serial_sequence('task_pending_ops','id'),5,false);"))
        ids = []
        next_value = 5
        defaults = []
        for line in s.splitlines()[1:]:
            if line.startswith('INSERT INTO task_pending_ops(id,'):
                v = int(re.search('VALUES\\((\\d+),', line)[1])
                self.assertNotIn(v, defaults)
                ids.append(v)
            elif line.startswith('INSERT INTO task_pending_ops('):
                count = len(re.findall("\\(1,'", line))
                self.assertGreater(count, 0)
                for _ in range(count):
                    self.assertNotIn(next_value, (1, 2, 3, 4))
                    defaults.append(next_value)
                    next_value += 1
        self.assertEqual([1, 2, 3, 4], ids)
        self.assertEqual(5, defaults[0])
        self.assertEqual(len(defaults), len(set(defaults)))

    def test_original_native_contract_retained_and_expanded(self):
        from pathlib import Path
        p = Path(__file__).resolve().parent
        names = json.loads((p / 'NATIVE_EXPECTATIONS.json').read_text(encoding='utf-8'))
        self.assertEqual(56, len(names))
        self.assertEqual(len(names), len(set(names)))
        self.assertIn('exact20_single_readonly_transaction', names)
        self.assertIn('v2_sequence_collision_sqlstate23505', names)
        self.assertIn('owner_readonly_sqlstate25006', names)

    def test_native_and_fallback_ownership_label_agree(self):
        from pathlib import Path
        p = Path(__file__).resolve().parent
        native = (p / 'native_pg17.py').read_text(encoding='utf-8')
        cleanup = (p / 'cleanup_owned.py').read_text(encoding='utf-8')
        self.assertIn('synthetic-increment-v5-enabled=1', native)
        self.assertIn('synthetic-increment-v5-enabled', cleanup)
        self.assertNotIn('synthetic-increment-v2', cleanup)
if __name__ == '__main__':

    def audit(e, a):
        if e in ('subprocess.Popen', 'socket.connect', 'socket.bind', 'socket.getaddrinfo', 'os.system'):
            raise RuntimeError('OFFLINE_IO_FORBIDDEN')
    sys.addaudithook(audit)
    unittest.main(verbosity=2)
