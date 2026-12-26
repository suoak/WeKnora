"""Synthetic failure records; no network, database, subprocess or raw output export."""
import contextlib,io,json,os,tempfile,unittest
from pathlib import Path
from unittest.mock import patch
import public_validate as v

class FailureObservabilityTest(unittest.TestCase):
    def test_stage_diagnostics_are_closed(self):
        plan={'roots':['TestClosed'],'required_subtests':[]}
        data=[{'Test':'TestClosed','Action':'output','Output':'private-path secret wiki_guard_stage=source_before_revoke code=OK wiki_guard_stage=source_authority code=SOURCE_UNVERIFIED wiki_guard_stage=private code=SECRET'},
              {'Test':'TestUnplanned/secret','Action':'output','Output':'wiki_guard_stage=startup code=OK'}]
        result=v.test_observations(data,plan,7)
        self.assertEqual(result['guard_stages'],{'TestClosed':{'source_before_revoke':'OK','source_authority':'SOURCE_UNVERIFIED'}})
        self.assertEqual(result['go_exit_code'],7)
        for value in ['private-path','SECRET','TestUnplanned','secret']:
            self.assertNotIn(value,json.dumps(result))
    def setUp(self):
        self.plan={'roots':['TestClosed'],'required_subtests':['TestClosed/child']}
        self.data=[{'Test':'TestClosed','Action':'run'},
                   {'Test':'TestClosed/child','Action':'fail'},
                   {'Test':'TestClosed','Action':'output','Output':'private-path DSN secret ERROR SQLSTATE 23505 WARNING: DATA RACE'},
                   {'Test':'TestClosed','Action':'fail'}]

    def test_closed_names_and_error_categories(self):
        data=self.data+[{'Test':'TestUnplanned/secret-path','Action':'fail'}]
        record=v.test_observations(data,self.plan,1)
        encoded=json.dumps(record)
        for value in ['private-path','DSN','secret','TestUnplanned']:
            self.assertNotIn(value,encoded)
        self.assertEqual(record['roots']['TestClosed'],'fail')
        self.assertEqual(record['required_subtests']['TestClosed/child'],'fail')
        self.assertIn('PG_UNIQUE_VIOLATION',record['error_categories'])
        self.assertIn('RACE_DETECTED',record['error_categories'])

    def test_later_pass_cannot_hide_failure_or_skip(self):
        for action in ['fail','skip']:
            data=[{'Test':'TestClosed','Action':action}]+[{'Test':n,'Action':'pass'} for n in self.plan['roots']+self.plan['required_subtests']]
            with self.assertRaises(v.Failure):v.verify_tests(data,self.plan)

    def test_no_events_marks_missing_and_package_failure(self):
        result=v.test_observations([],self.plan,1)
        self.assertEqual(result['roots']['TestClosed'],'not_observed')
        self.assertIn('GO_PACKAGE_FAILURE',result['error_categories'])

    def test_bad_event_shape_is_closed_failure(self):
        for value in ['[]','null','{"Test": []}','{"Output": 42}']:
            with self.assertRaises(v.Failure):v.events(value)

    def test_main_retains_named_suite_before_failure(self):
        plan=json.loads((v.HERE/'plan.json').read_bytes())['repository']
        data=[{'Test':n,'Action':'pass'} for n in plan['roots']+plan['required_subtests']]
        data+=[{'Test':plan['roots'][0],'Action':'fail'}]
        class FakeRunner:
            def __init__(self,*args):pass
            def ok(self,*args,**kwargs):return '\n'.join(plan['roots'])
            def run(self,*args,**kwargs):return 1,'\n'.join(json.dumps(x) for x in data)
        with tempfile.TemporaryDirectory() as name:
            event=Path(name)/'event.json';event.write_text('{}')
            with patch.dict(os.environ,{'RUNNER_TEMP':name,'GITHUB_EVENT_PATH':str(event)}),patch.object(v,'entry_gate'),patch.object(v,'preflight',return_value={}),patch.object(v,'red_cases',return_value={}),patch.object(v,'Runner',FakeRunner),contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(v.main(),1)
            summary=json.loads((Path(name)/'wiki-validation-public/summary.json').read_bytes())
            self.assertEqual(summary['failure_code'],'TEST_FAILED')
            self.assertEqual(summary['suites']['repository']['roots'][plan['roots'][0]],'fail')

    def test_timeout_keeps_closed_expected_names(self):
        class FakeRunner:
            def ok(self,*args):raise v.Failure('SUBPROCESS_TIMEOUT')
        record={}
        with self.assertRaises(v.Failure):v.suite(FakeRunner(),'repository',report=record)
        self.assertEqual(record['failure_code'],'SUBPROCESS_TIMEOUT')
        self.assertTrue(record['roots'])
        self.assertTrue(all(x=='not_observed' for x in record['roots'].values()))

if __name__=='__main__':unittest.main()
