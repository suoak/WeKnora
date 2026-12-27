import unittest
from unittest.mock import patch
import factor_probe as f

class Contracts(unittest.TestCase):
    def test_exact_unique_28(self):
        cases=f.expected_cases()
        self.assertEqual(28,len(cases))
        self.assertEqual(28,len({tuple(s.values()) for s in cases}))
        self.assertEqual(16,sum(s['auth']=='trust' for s in cases))
    def test_all_contracts_and_every_field_mutation(self):
        for s in f.expected_cases():
            actual=f.expected_outcome(s)
            actual.update(pgpass_open=0,pgpass_access=0,service_open=0,service_access=0)
            if s['mode'].startswith('DEFAULT'):
                actual['pgpass_open' if s['mode']=='DEFAULT_PASS_CANARY' else 'service_open']=1
            f.verify(s,actual)
            for key in f.expected_outcome(s):
                bad=dict(actual);bad[key]=None
                with self.assertRaises(f.probe.ProbeFailure):f.verify(s,bad)
                bad=dict(actual);del bad[key]
                with self.assertRaises(f.probe.ProbeFailure):f.verify(s,bad)
    def test_default_read_is_failure(self):
        s=f.expected_cases()[0];a=f.expected_outcome(s)
        a.update(pgpass_open=0,pgpass_access=1,service_open=0,service_access=0)
        with self.assertRaises(f.probe.ProbeFailure):f.verify(s,a)
    def test_dead_positive_control_fails(self):
        for s in f.expected_cases():
            if not s['mode'].startswith('DEFAULT'):continue
            a=f.expected_outcome(s);a.update(pgpass_open=0,pgpass_access=0,service_open=0,service_access=0)
            with self.assertRaises(f.probe.ProbeFailure):f.verify(s,a)
    def test_two_factors_only(self):
        with patch.object(f,'BASE_ARGV',return_value=['docker','exec','psql','PGPASSFILE=/dev/null','PGSERVICEFILE=/dev/null']):
            for mode,(p,s) in f.MODES.items():
                a=f.argv_for('fake','root',mode,'protocol')
                self.assertEqual(['docker','exec','psql','PGPASSFILE='+p,'PGSERVICEFILE='+s],a)
    def test_invalid_user_method_mode_rejected(self):
        for args in [('fake','nobody','NN','direct'),('fake','root','ZZ','direct')]:
            with self.assertRaises(f.probe.ProbeFailure):f.argv_for(*args)
    def test_framework_exception_propagates_and_observer_closes(self):
        with patch.object(f,'Watcher') as watcher,patch.object(f.subprocess,'Popen',side_effect=RuntimeError('SYNTHETIC_SECRET')):
            with self.assertRaises(RuntimeError):f.one('fake','root','NN','direct')
            watcher.return_value.close.assert_called_once()
    def test_safe_classifier_does_not_copy_sensitive_text(self):
        for raw in (b'WARNING: SYNTHETIC_SECRET /private/path\n',b'psql: error: SYNTHETIC_SECRET\n',b'opaque SYNTHETIC_SECRET\n'):
            result=f.client.classify_client_stderr(raw)
            self.assertNotIn('SYNTHETIC_SECRET',str(result))
            self.assertNotIn('/private/path',str(result))

if __name__=='__main__':unittest.main()
