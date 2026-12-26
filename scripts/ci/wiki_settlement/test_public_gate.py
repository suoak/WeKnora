"""No external resources: entry, test-selection and red-result gate checks."""
import copy,unittest
from public_validate import entry_gate,verify_tests,check_red,Failure,BRANCH,ZERO

class PublicGateTest(unittest.TestCase):
    def setUp(self):
        self.env={'GITHUB_REPOSITORY_ID':'1341379570','GITHUB_REPOSITORY':'suoak/WeKnora','GITHUB_EVENT_NAME':'push','GITHUB_REF':'refs/heads/'+BRANCH,'GITHUB_RUN_ATTEMPT':'1','GITHUB_SHA':'a'*40}
        self.event={'created':True,'deleted':False,'forced':False,'before':ZERO,'after':'a'*40,'head_commit':{'id':'a'*40,'tree_id':'b'*40}}
        self.env.update(GITHUB_WORKFLOW_REF='suoak/WeKnora/.github/workflows/wiki-settlement-validation.yml@refs/heads/'+BRANCH,GITHUB_WORKFLOW_SHA='a'*40)
        self.plan={'roots':['TestRequired'],'required_subtests':['TestRequired/postgres'],'excluded_unrepresentable_subtests':[]}
        self.events=[{'Test':n,'Action':'pass'} for n in ['TestRequired','TestRequired/postgres']]
    def test_initial_event(self):entry_gate(self.env,self.event)
    def test_wrong_identity(self):
        for key,value in [('GITHUB_REPOSITORY_ID','1'),('GITHUB_REPOSITORY','fork/WeKnora'),('GITHUB_EVENT_NAME','workflow_dispatch'),('GITHUB_REF','refs/heads/main'),('GITHUB_RUN_ATTEMPT','2'),('GITHUB_SHA','invalid'),('GITHUB_WORKFLOW_REF','default-branch-workflow'),('GITHUB_WORKFLOW_SHA','b'*40)]:
            with self.subTest(key=key):
                env=dict(self.env);env[key]=value
                with self.assertRaises(Failure):entry_gate(env,self.event)
    def test_noncreation_event(self):
        for key,value in [('created',False),('deleted',True),('forced',True),('before','b'*40),('after','b'*40)]:
            with self.subTest(key=key):
                event=copy.deepcopy(self.event);event[key]=value
                with self.assertRaises(Failure):entry_gate(self.env,event)
    def test_pass(self):verify_tests(self.events,self.plan)
    def test_empty_plan(self):
        with self.assertRaises(Failure):verify_tests([],{'roots':[],'required_subtests':[]})
    def test_missing_root_or_child(self):
        for data in [[],self.events[:1]]:
            with self.assertRaises(Failure):verify_tests(data,self.plan)
    def test_any_skip_rejected(self):
        for name in ['TestRequired','TestRequired/postgres','TestRequired/optional']:
            with self.assertRaises(Failure):verify_tests(self.events+[{'Test':name,'Action':'skip'}],self.plan)
    def test_failure_rejected(self):
        with self.assertRaises(Failure):verify_tests(self.events+[{'Test':'TestRequired','Action':'fail'}],self.plan)
    def test_bad_red_case(self):
        with self.assertRaises(Failure):check_red('',1,['TestRequired'],['exact assertion'])
    def test_exact_red_case(self):
        result=check_red('{"Test":"TestRequired","Action":"fail","Output":"exact assertion"}\n',1,['TestRequired'],['exact assertion'])
        self.assertTrue(result['exact_assertions_observed'])

if __name__=='__main__':unittest.main(verbosity=0)
