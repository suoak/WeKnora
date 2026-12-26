"""Closed checkout identities and invalid-event status preservation."""
import unittest,json,os
from unittest.mock import patch
import public_validate as v

class CheckoutGateTest(unittest.TestCase):
    def test_exact_parent_and_tree(self):
        self.check(v.BASE,'b'*40)

    def check(self,parent,tree):
        class Fake:
            def ok(self,args):
                if args[1]=='rev-parse':return tree if args[2]=='HEAD^{tree}' else 'a'*40
                if args[1]=='show':return parent
                if args[1]=='status':return ''
                raise AssertionError('unreviewed call')
        with patch.dict(os.environ,GITHUB_SHA='a'*40):
            v.checkout_identity(Fake(),{'head_commit':{'tree_id':'b'*40}})

    def test_wrong_parent(self):
        with self.assertRaisesRegex(v.Failure,'^PUBLIC_PARENT$'):self.check('c'*40,'b'*40)

    def test_multiple_parents(self):
        with self.assertRaisesRegex(v.Failure,'^PUBLIC_PARENT$'):self.check(v.BASE+' '+'c'*40,'b'*40)

    def test_wrong_tree(self):
        with self.assertRaisesRegex(v.Failure,'^PUBLIC_TREE$'):self.check(v.BASE,'c'*40)

    def test_invalid_events_keep_go_exit(self):
        plan=json.loads((v.HERE/'plan.json').read_bytes())['repository']
        class Fake:
            def ok(self,*args):return '\n'.join(plan['roots'])
            def run(self,*args):return 7,'not-json'
        result={}
        with self.assertRaisesRegex(v.Failure,'^INVALID_TEST_EVENTS$'):v.suite(Fake(),'repository',report=result)
        self.assertEqual(result['go_exit_code'],7)
        self.assertTrue(result['roots'])

if __name__=='__main__':unittest.main()
