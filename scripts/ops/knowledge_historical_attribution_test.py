"""Native PostgreSQL operator checks; requires a dedicated synthetic database."""
import importlib.util
import os
from pathlib import Path
import unittest
import uuid

spec = importlib.util.spec_from_file_location('operator_under_test', Path(__file__).with_name('knowledge_historical_attribution.py'))
op = importlib.util.module_from_spec(spec)
spec.loader.exec_module(op)


@unittest.skipUnless(os.environ.get('HISTORICAL_ATTRIBUTION_TEST_DATABASE') == 'synthetic_history_test',
                     'dedicated synthetic PostgreSQL database required')
class NativeOperatorTest(unittest.TestCase):
    def setUp(self):
        self.schema = 'history_' + uuid.uuid4().hex
        self.db = op.Psql(os.environ.get('HISTORICAL_ATTRIBUTION_TEST_CONTAINER'))
        if os.environ.get('HISTORICAL_ATTRIBUTION_TEST_CONTAINER'):
            self.db.command[3:3] = ['-e', 'POSTGRES_DB=synthetic_history_test', '-e', 'PGOPTIONS=-csearch_path='+self.schema]
        else:
            os.environ['PGDATABASE'] = 'synthetic_history_test'
            os.environ['PGOPTIONS'] = '-csearch_path='+self.schema
        self.assertEqual(self.db.identity()['database'], 'synthetic_history_test')
        self.db.query('CREATE SCHEMA '+self.schema+''';
CREATE TABLE knowledges(id varchar(36) PRIMARY KEY,tenant_id bigint,knowledge_base_id varchar(36),channel text,
 ingestion_record jsonb,metadata jsonb,body text,proof text,created_at timestamptz DEFAULT now(),deleted_at timestamptz);
CREATE TABLE users(id text PRIMARY KEY,username text,tenant_id bigint,deleted_at timestamptz);
CREATE TABLE tenant_members(user_id text,tenant_id bigint,status text,deleted_at timestamptz);
CREATE TABLE knowledge_bases(id text PRIMARY KEY,tenant_id bigint,creator_id text);
CREATE TABLE audit_logs(id bigserial PRIMARY KEY,tenant_id bigint,actor_user_id text,actor_role text,action text,
 scope_type text,scope_id text,target_type text,target_id text,outcome text,details jsonb,created_at timestamptz DEFAULT now());
CREATE TABLE tenant_api_keys(id bigint,tenant_id bigint,scope_type text,owner_user_id text);
CREATE TABLE api_key_tenant_scopes(api_key_id bigint,tenant_id bigint);
INSERT INTO users VALUES('creator','Audited creator',1,NULL),('registered','Registered owner',1,NULL),
 ('foreign','Other tenant',2,NULL),('deleted','Deleted',1,now()),('system-1','Compatibility',1,NULL);
INSERT INTO knowledge_bases VALUES('kb',1,'registered'),('other-kb',1,'foreign'),('deleted-kb',1,'deleted'),('system-kb',1,'system-1');
INSERT INTO knowledges(id,tenant_id,knowledge_base_id,body,proof) VALUES
 ('audit',1,'kb','body A','proof A'),('verified',1,'kb','body V','proof V'),
 ('foreign',1,'other-kb','body F','proof F'),('deleted',1,'deleted-kb','body D','proof D'),
 ('synthetic',1,'system-kb','body S','proof S');
UPDATE knowledges SET metadata='{"submitter":{"user_id":"creator"}}' WHERE id='verified';
INSERT INTO audit_logs(tenant_id,actor_user_id,action,scope_type,scope_id,target_type,target_id,outcome,details)
 VALUES(1,'creator','kb.created','knowledge_base','kb','knowledge_base','kb','success','{}');
SELECT to_json(true);''')
        migration = Path(__file__).resolve().parents[2]/'migrations/versioned/003066_knowledge_historical_attribution.up.sql'
        self.db.query(migration.read_text()+' SELECT to_json(true);')

    def tearDown(self):
        self.db.query('DROP SCHEMA '+self.schema+' CASCADE; SELECT to_json(true);')

    def snapshot(self):
        return self.db.readonly("SELECT to_json(md5(jsonb_agg(to_jsonb(k) ORDER BY id)::text)) FROM knowledges k")

    def make_plan(self):
        return op.plan(self.db, '2099-01-01T00:00:00Z')

    def test_apply_reapply_revert_preserves_every_original_column(self):
        original = self.snapshot()
        value = self.make_plan()
        self.assertEqual([(r['id'],r['user_id'],r['basis']) for r in value['rows']], [('audit','creator','kb_creation_audit')])
        op.validate_plan(self.db, value, value['sha256'])
        result = self.db.query(op.apply_batch_sql(value, value['rows']))
        self.assertEqual(len(result['inserted']), 1)
        self.assertEqual(result['audit_events'], 1)
        self.assertEqual(self.db.query(op.apply_batch_sql(value, value['rows']))['inserted'], [])
        self.assertEqual(self.snapshot(), original)
        self.assertEqual(self.db.query(op.revert_sql(value,result['inserted']))['removed'], 1)
        self.assertEqual(self.snapshot(), original)
        self.assertEqual(self.db.query(op.revert_sql(value,result['inserted']))['removed'], 0)

    def test_conflicting_creator_audits_use_explicit_registered_ownership(self):
        self.db.query("INSERT INTO audit_logs(tenant_id,actor_user_id,action,scope_type,scope_id,target_type,target_id,outcome,details) VALUES(1,'registered','kb.created','knowledge_base','kb','knowledge_base','kb','success','{}'); SELECT to_json(true);")
        row = self.make_plan()['rows'][0]
        self.assertEqual((row['user_id'],row['basis'],row['source_audit_ids']), ('registered','kb_creator_record',[]))

    def test_changed_original_or_new_verified_submitter_is_skipped(self):
        for mutation in ["body='changed'", "metadata='{\"submitter\":{\"user_id\":\"registered\"}}'", "knowledge_base_id='other-kb'"]:
            value = self.make_plan()
            self.db.query("UPDATE knowledges SET "+mutation+" WHERE id='audit'; SELECT to_json(true);")
            self.assertEqual(self.db.query(op.apply_batch_sql(value,value['rows']))['inserted'], [])
            self.db.query("UPDATE knowledges SET body='body A',metadata=NULL,knowledge_base_id='kb' WHERE id='audit'; SELECT to_json(true);")

    def test_changed_supplement_is_not_reverted(self):
        value = self.make_plan()
        result = self.db.query(op.apply_batch_sql(value,value['rows']))
        self.db.query("UPDATE knowledge_historical_attributions SET user_id='registered'; SELECT to_json(true);")
        self.assertEqual(self.db.query(op.revert_sql(value,result['inserted']))['removed'], 0)

    def test_committed_batch_can_recover_a_missing_local_receipt(self):
        value = self.make_plan()
        result = self.db.query(op.apply_batch_sql(value,value['rows']))
        recovered = op.reconcile_receipt(self.db,value,{'inserted':[]})
        self.assertEqual(recovered['inserted'],result['inserted'])
        self.db.query("UPDATE knowledge_historical_attributions SET user_id='registered'; SELECT to_json(true);")
        with self.assertRaisesRegex(ValueError,'unreviewed or modified'):
            op.reconcile_receipt(self.db,value,recovered)

    def test_plan_checksum_and_target_are_bound(self):
        value = self.make_plan()
        with self.assertRaisesRegex(ValueError, 'checksum'):
            op.validate_plan(self.db,value,'incorrect')
        value['target']['database'] = 'other_database'
        value.pop('sha256')
        value['sha256'] = op.digest(value)
        with self.assertRaisesRegex(ValueError, 'wrong target'):
            op.validate_plan(self.db,value,value['sha256'])

    def test_plan_covers_multiple_native_reader_pages(self):
        self.db.query("INSERT INTO knowledges(id,tenant_id,knowledge_base_id,body,proof) "
                      "SELECT 'page-'||n,1,'kb','unchanged body','unchanged proof' FROM generate_series(1,201) n; SELECT to_json(true);")
        value = self.make_plan()
        self.assertEqual(len(value['rows']),202)
        self.assertEqual(len({r['id'] for r in value['rows']}),202)
        self.assertTrue(all(r['basis']=='kb_creation_audit' for r in value['rows']))


if __name__ == '__main__':
    unittest.main(verbosity=2)
