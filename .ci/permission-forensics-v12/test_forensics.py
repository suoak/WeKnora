import json,unittest
from unittest.mock import patch
import permission_forensics as f
class Forensics(unittest.TestCase):
    def test_mode_bits_false_positive_and_real_anomaly_separate(self):
        self.assertEqual('MODE_BITS_ALLOW_KERNEL_DENIES',f.classify(1,-1,30,True))
        self.assertEqual('READONLY_KERNEL_ALLOWED_ANOMALY',f.classify(1,0,0,True))
        self.assertEqual('AGREE_ALLOW',f.classify(1,0,0,False))
    def test_unavailable_or_disappeared_not_permission_pass(self):
        self.assertEqual('KERNEL_CHECK_UNAVAILABLE',f.classify(1,-1,38,True))
        self.assertEqual('OBJECT_DISAPPEARED',f.classify(0,-1,2,True))
        self.assertEqual('UNKNOWN',f.classify(0,-1,999,True))
    def test_bad_rows_fail(self):
        for row in (b'IDENTITY_OK\n0 1 0 13\n',b'IDENTITY_OK\n1 1 -1 30\n',b'SYNTHETIC_SECRET\n'):
            with self.assertRaises(f.probe.ProbeFailure):f.parse(row,[('/','ROOT_DIRECTORY')],{'/':{'opts':{'ro'}}})
    def test_output_has_only_class_flags_and_safe_enums(self):
        r=f.parse(b'IDENTITY_OK\n0 1 -1 30\n',[('/synthetic/private','ROOT_DIRECTORY')],{'/synthetic/private':{'opts':{'ro'}}})
        self.assertNotIn('/synthetic/private',json.dumps(r));self.assertEqual('EROFS',r[0]['kernel_error'])
    def test_root_and_nonroot_uids_and_caps_required(self):
        for uid,role in ((0,'ROOT'),(999,'NONROOT')):
            raw=f'Uid:\t{uid}\t{uid}\t{uid}\t{uid}\nCapEff:\t0\nNoNewPrivs:\t1\n'.encode()
            self.assertTrue(f.checked_identity(raw,role)['uid_role_confirmed'])
        for raw in (b'Uid:\t0 0 0 0\nCapEff:\t1\nNoNewPrivs:\t1\n',b'Uid:\t1 0 0 0\nCapEff:\t0\nNoNewPrivs:\t1\n'):
            with self.assertRaises(f.probe.ProbeFailure):f.checked_identity(raw,'ROOT')
    def test_audit_blocks_all_db_exec_but_allows_only_diagnostic_exec(self):
        cid='a'*64;f.probe.OWNED.add(cid)
        try:
            for program in ('psql','postgres','initdb','pg_ctl'):
                with self.assertRaises(f.probe.ProbeFailure):f.forbidden_db_audit('subprocess.Popen',('docker',['docker','exec',cid,program],None,None))
            f.forbidden_db_audit('subprocess.Popen',('docker',['docker','exec','--user','postgres',cid,'cat','/proc/self/status'],None,None))
        finally:f.probe.OWNED.discard(cid)
if __name__=='__main__':unittest.main()
