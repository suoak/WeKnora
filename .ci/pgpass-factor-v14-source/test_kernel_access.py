import unittest
import runtime_probe as r
import fixture_guard as g

def status(uid):return f'Uid:\t{uid} {uid} {uid} {uid}\nCapEff:\t0\nNoNewPrivs:\t1\n'.encode()
class KernelAccess(unittest.TestCase):
    def test_uid_roles(self):
        self.assertTrue(r.checked_identity(status(0),'ROOT',g.fail))
        self.assertTrue(r.checked_identity(status(999),'NONROOT',g.fail))
        for raw,role in ((status(0),'NONROOT'),(status(999),'ROOT'),(status(0).replace(b'CapEff:\t0',b'CapEff:\t1'),'ROOT'),(status(0).replace(b'0 0 0 0',b'0 1 0 0'),'ROOT')):
            with self.assertRaises(g.probe.ProbeFailure):r.checked_identity(raw,role,g.fail)
    def sample(self,write,error):
        def command(argv,phase,**kwargs):
            self.assertEqual('ROOT' if argv[argv.index('--user')+1]=='root' else 'NONROOT',argv[argv.index('--')+1])
            return f'0 16877 0 0 1 0 0 {write} 0 -1 {error}\n'.encode()
        return r.metadata('synthetic',['/'],[],command,g.fail)
    def test_readonly_root_kernel_denial_is_used(self):
        for error in (1,13,30):
            result=self.sample(0,error)
            self.assertEqual(0,result['root']['/']['writable']);self.assertEqual(error,result['root']['/']['kernel_errno'])
    def test_writable_tmpfs_positive(self):self.assertEqual(1,self.sample(1,0)['root']['/']['writable'])
    def test_unavailable_unknown_and_inconsistent_fail(self):
        for write,error in ((0,38),(0,22),(0,2),(0,999),(0,0),(1,30),(2,0)):
            with self.assertRaises(g.probe.ProbeFailure):self.sample(write,error)
    def test_bad_numeric_row_fails(self):
        for raw in (b'0 1\n',b'0 SECRET\n',b'1 16877 0 0 1 0 0 0 0 -1 30\n'):
            with self.assertRaises(g.probe.ProbeFailure):r.metadata('synthetic',['/'],[],lambda *a,**k:raw,g.fail)
    def test_kernel_writable_readonly_root_still_rejected(self):
        from test_fixture_guard import mountinfo,metadata,evaluate
        raw=mountinfo();meta=metadata(raw)
        meta['root']['/']['writable']=1
        with self.assertRaises(g.probe.ProbeFailure):evaluate(raw,meta=meta)
    def test_metadata_has_effective_kernel_query_and_no_mode_bit_fallback(self):
        self.assertIn('syscall(439,-100,$name,2,512)',r.METADATA)
        self.assertNotIn('-w $arg',r.METADATA)
if __name__=='__main__':unittest.main()
