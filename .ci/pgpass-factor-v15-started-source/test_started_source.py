import copy,contextlib,io,json,unittest,tempfile
from pathlib import Path
from unittest.mock import patch
import fixture_guard as g
from test_fixture_guard import fixture,mountinfo,metadata,CID

def running():
    c=fixture();c['State']={'Running':True};return c
class StartedSource(unittest.TestCase):
    def setUp(self):g.reset();g.probe.RUNTIME_IMAGE_ID=g.probe.IMAGE['config_digest']
    def get(self,before,after):
        with patch.object(g,'command',return_value=json.dumps([after]).encode()):return g.started_source_snapshot(CID,before)
    def test_all_field_kinds_are_closed(self):
        for c,wanted in (({},'MISSING'),({'x':None},'NULL'),({'x':''},'EMPTY_STRING'),({'x':'relative'},'RELATIVE_STRING'),({'x':'/absolute'},'ABSOLUTE_STRING'),({'x':3},'UNSUPPORTED_TYPE')):
            self.assertEqual(wanted,g.source_field_kind(c,'x'))
    def test_empty_before_valid_after_is_used(self):
        before=fixture()
        for key in g.SNAPSHOT_FIELDS.values():before[key]=''
        out=io.StringIO()
        with contextlib.redirect_stdout(out):after,policy=self.get(before,running())
        self.assertTrue(after['ResolvConfPath'].startswith('/'))
        e=json.loads(out.getvalue().split('=',1)[1])
        self.assertTrue(all(v=={'before_start':'EMPTY_STRING','after_start':'ABSOLUTE_STRING'} for v in e['field_kinds'].values()))
        self.assertFalse(e['raw_values_retained'])
        self.assertNotIn(CID,out.getvalue());self.assertNotIn('/synthetic/',out.getvalue())
    def test_misbound_container_and_declarations_rejected(self):
        after=running();after['Id']='b'*64
        with self.assertRaises(g.probe.ProbeFailure) as c:self.get(fixture(),after)
        self.assertEqual('SOURCE_POST_CID_MISMATCH',c.exception.code)
        after=running();after['HostConfig']['Binds']=['synthetic:/run/unapproved:ro']
        with self.assertRaises(g.probe.ProbeFailure):self.get(fixture(),after)
        before=fixture();before['Id']='b'*64
        with self.assertRaises(g.probe.ProbeFailure) as c:self.get(before,running())
        self.assertEqual('SOURCE_PRE_CID_MISMATCH',c.exception.code)
    def test_missing_null_empty_relative_type_post_fields_rejected(self):
        for kind,wanted in (('missing','SOURCE_POST_FIELD_MISSING'),(None,'SOURCE_POST_FIELD_NULL'),('','SOURCE_POST_FIELD_EMPTY'),('relative','SOURCE_POST_FIELD_RELATIVE'),(3,'SOURCE_POST_FIELD_TYPE')):
            after=running()
            if kind=='missing':del after['ResolvConfPath']
            else:after['ResolvConfPath']=kind
            with contextlib.redirect_stdout(io.StringIO()),self.assertRaises(g.probe.ProbeFailure) as c:self.get(fixture(),after)
            self.assertEqual(wanted,c.exception.code)
    def test_stopped_or_malformed_post_inspect_rejected(self):
        after=running();after['State']['Running']=False
        with self.assertRaises(g.probe.ProbeFailure) as c:self.get(fixture(),after)
        self.assertEqual('SOURCE_POST_NOT_RUNNING',c.exception.code)
        for raw in (b'[]',b'{}',b'null',b'not-json'):
            with patch.object(g,'command',return_value=raw),self.assertRaises(g.probe.ProbeFailure) as c:g.started_source_snapshot(CID,fixture())
            self.assertEqual('SOURCE_POST_INSPECT_INVALID',c.exception.code)
    def test_valid_after_still_must_match_kernel_source(self):
        import mount_policy as m
        after=running();after['HostsPath']='/synthetic/other/'+CID+'/hosts'
        with contextlib.redirect_stdout(io.StringIO()):refreshed,_=self.get(fixture(),after)
        raw=mountinfo()
        with contextlib.redirect_stdout(io.StringIO()),self.assertRaises(g.probe.ProbeFailure) as c:m.evaluate(raw,'/var/run/postgresql',refreshed,metadata(raw),g)
        self.assertEqual('SOURCE_ROOT_PATH_MISMATCH',c.exception.code)
    def test_complete_lifecycle_rechecks_running_sources_before_initdb(self):
        before=fixture()
        for key in g.SNAPSHOT_FIELDS.values():before[key]=''
        after=running();raw=mountinfo('/run/postgresql',rw=True,variant=True);meta=metadata(raw);calls=[]
        def fake(argv,phase,timeout=5,input=None):
            calls.append(phase)
            if phase=='FIXTURE_CREATE':return CID.encode()
            if phase=='FIXTURE_INSPECT':return json.dumps([before]).encode()
            if phase=='FIXTURE_INSPECT_RUNNING':return json.dumps([after]).encode()
            if phase in ('FIXTURE_PRIVILEGES','RUNTIME_PRIVILEGES'):
                uid=0 if '--user' in argv and argv[argv.index('--user')+1]=='root' else 999
                return f'Uid:\t{uid} {uid} {uid} {uid}\nCapEff:\t0\nNoNewPrivs:\t1\n'.encode()
            if phase=='RUNTIME_INOTIFY_CAPABILITY':return b'INOTIFY_CAPABILITY_OK\n'
            if phase=='RUNTIME_NETWORK':return b'NETWORK_ISOLATION_OK\n'
            if phase=='FIXTURE_SOCKET_PATH':return b'/run/postgresql\n'
            if phase=='FIXTURE_MOUNTINFO':return raw
            if phase=='RUNTIME_PERMISSION_METADATA':
                user=argv[argv.index('--user')+1];paths=[x[2:] for x in argv[argv.index('--')+2:]]
                return ''.join(' '.join(map(str,[i]+[meta[user][p][k] for k in ('mode','uid','gid','nlink','rdev','size','writable','symlink','entries')]+[0 if meta[user][p]['writable'] else 13]))+'\n' for i,p in enumerate(paths)).encode()
            if phase=='FIXTURE_UID':return b'999\n'
            if phase=='FIXTURE_VERSION':return b'synthetic 17.9\n'
            return b''
        with tempfile.TemporaryDirectory() as temp:
            (Path(temp)/'home').mkdir()
            with patch.dict(g.os.environ,{'HOME':str(Path(temp)/'home'),'PROBE_LEDGER':str(Path(temp)/'owned-containers.txt')}),patch.object(g,'command',side_effect=fake),contextlib.redirect_stdout(io.StringIO()):g.create_cluster('trust')
        g.probe.OWNED.discard(CID)
        self.assertLess(calls.index('FIXTURE_START'),calls.index('FIXTURE_INSPECT_RUNNING'))
        self.assertLess(calls.index('FIXTURE_INSPECT_RUNNING'),calls.index('RUNTIME_PERMISSION_METADATA'))
        self.assertLess(calls.index('RUNTIME_PERMISSION_METADATA'),calls.index('FIXTURE_INITDB'))
if __name__=='__main__':unittest.main()
