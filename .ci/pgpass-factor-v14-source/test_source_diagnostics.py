import copy,contextlib,io,json,stat,unittest,itertools
import mount_policy as m
import fixture_guard as g
from test_fixture_guard import fixture,mountinfo,metadata

def values():
    cid='a'*64;dest='/etc/hosts';source='/synthetic/docker/containers/'+cid+'/hosts'
    a={'mode':stat.S_IFREG|0o644,'uid':0,'gid':0,'nlink':1,'symlink':0,'size':100}
    b={'writable':0};row={'root':source,'fs':'ext4'}
    return source,cid,dest,row,a,b
def old_accept(source,cid,filename,row,a,b):
    return (isinstance(source,str) and source.startswith('/') and source.endswith('/'+cid+'/'+filename)
      and '/..' not in source and row['root']==source and row['fs'] in m.ROOT_FS and stat.S_ISREG(a['mode'])
      and a['uid']==0 and a['gid']==0 and a['nlink']==1 and not a['symlink'] and a['mode']&0o133==0
      and 0<=a['size']<=65536 and b['writable']==0)

class SourceDiagnostics(unittest.TestCase):
    def setUp(self):g.reset()
    def test_valid_source_unchanged(self):
        out=io.StringIO()
        with contextlib.redirect_stdout(out):m.require_source(*values(),g)
        e=json.loads(out.getvalue().split('=',1)[1]);self.assertEqual('NONE',e['first_reject_reason']);self.assertEqual('EXACT_DECLARED_PATH',e['path_relation'])
    def test_each_predicate_specific_rejection(self):
        changes=[('SOURCE_PATH_TYPE_INVALID',0,None),('SOURCE_PATH_NOT_ABSOLUTE',0,'relative'),
         ('SOURCE_CID_FILENAME_MISMATCH',0,'/synthetic/other/hosts'),('SOURCE_PATH_TRAVERSAL',0,'/../synthetic/'+('a'*64)+'/hosts'),
         ('SOURCE_ROOT_PATH_MISMATCH',3,('root','/another/root')),('SOURCE_FS_UNAPPROVED',3,('fs','unknown')),
         ('SOURCE_NOT_REGULAR_FILE',4,('mode',stat.S_IFDIR|0o644)),('SOURCE_UID_NOT_ROOT',4,('uid',9)),
         ('SOURCE_GID_NOT_ROOT',4,('gid',9)),('SOURCE_MULTIPLE_LINKS',4,('nlink',2)),('SOURCE_SYMLINK',4,('symlink',1)),
         ('SOURCE_MODE_UNSAFE',4,('mode',stat.S_IFREG|0o666)),('SOURCE_SIZE_UNBOUNDED',4,('size',65537)),
         ('SOURCE_NONROOT_KERNEL_WRITABLE',5,('writable',1))]
        for reason,index,change in changes:
            v=list(values())
            if index==0:v[index]=change
            else:v[index][change[0]]=change[1]
            with contextlib.redirect_stdout(io.StringIO()),self.assertRaises(g.probe.ProbeFailure) as caught:m.require_source(*v,g)
            self.assertEqual(reason,caught.exception.code)
    def test_same_suffix_different_prefix_is_unproven_and_rejected(self):
        v=list(values());v[3]['root']='/other/backend/'+v[1]+'/hosts';out=io.StringIO()
        with contextlib.redirect_stdout(out),self.assertRaises(g.probe.ProbeFailure):m.require_source(*v,g)
        e=json.loads(out.getvalue().split('=',1)[1]);self.assertEqual('OWNED_SUFFIX_ONLY_UNPROVEN',e['path_relation']);self.assertFalse(e['policy_relaxed'])
    def test_boolean_output_does_not_leak_paths_cid_or_values(self):
        v=list(values());v[4]['uid']=123456;out=io.StringIO()
        with contextlib.redirect_stdout(out),self.assertRaises(g.probe.ProbeFailure):m.require_source(*v,g)
        text=out.getvalue()
        for secret in (v[0],v[1],'123456'):self.assertNotIn(secret,text)
        e=json.loads(text.split('=',1)[1]);self.assertTrue(all(type(v) is bool for v in e['checks'].values()))
    def test_acceptance_equivalence_to_v13_cross_product(self):
        for source_kind,fs,uid,nlink,mode,size,write in itertools.product((0,1,2),('ext4','unknown'),(0,1),(1,2),(0o644,0o666),(-1,100,65537),(0,1)):
            v=list(values());v[0]=None if source_kind==0 else v[0] if source_kind==1 else '/other/path';v[3]['fs']=fs
            v[4].update(uid=uid,nlink=nlink,mode=stat.S_IFREG|mode,size=size);v[5]['writable']=write
            self.assertEqual(bool(old_accept(v[0],v[1],'hosts',v[3],v[4],v[5])),all(m.source_checks(v[0],v[1],'hosts',v[3],v[4],v[5]).values()))
    def test_invalid_inspect_id_has_specific_closed_reason(self):
        raw=mountinfo();c=fixture();c['Id']='bad'
        with contextlib.redirect_stdout(io.StringIO()),self.assertRaises(g.probe.ProbeFailure) as caught:m.evaluate(raw,'/var/run/postgresql',c,metadata(raw),g)
        self.assertEqual('SOURCE_INSPECT_ID_INVALID',caught.exception.code)
if __name__=='__main__':unittest.main()
