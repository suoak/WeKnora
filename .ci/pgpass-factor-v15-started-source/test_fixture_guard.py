import copy,json,stat,subprocess,unittest
from unittest.mock import patch
import fixture_guard as g
import mount_policy as m
import runtime_probe as runtime
import factor_probe as f
CID='a'*64
def fixture():
    c={'Id':CID,'Image':g.probe.IMAGE['config_digest'],'Config':{'User':'postgres'},'Mounts':[],
      'HostConfig':{'NetworkMode':'none','ReadonlyRootfs':True,'Privileged':False,'IpcMode':'private',
       'CgroupnsMode':'private','PidMode':'','PortBindings':{},'PidsLimit':64,'Memory':536870912,'CapAdd':[],
       'CapDrop':['ALL'],'SecurityOpt':['no-new-privileges'],'Tmpfs':dict(g.TMPFS),
       'Binds':None,'Mounts':None,'VolumesFrom':None,'Devices':[],'DeviceRequests':[],
       'MaskedPaths':['/proc/kcore','/proc/acpi','/proc/asound'],'ReadonlyPaths':['/proc/sys']}}
    for key,name in (('ResolvConfPath','resolv.conf'),('HostnamePath','hostname'),('HostsPath','hosts')):c[key]='/synthetic/docker/containers/'+CID+'/'+name
    return c
def mountinfo(socket='/var/run/postgresql',rw=False,variant=False):
    rows=[];c=fixture()
    def row(dest,fs,opts,root='/'):rows.append(f'{len(rows)+1} 0 0:1 {root} {dest} {opts} - {fs} synthetic rw\n')
    for dest,(fs,ro) in g.SYSTEM.items():row(dest,fs,'ro' if ro else 'rw')
    for dest,key in (('/etc/resolv.conf','ResolvConfPath'),('/etc/hostname','HostnamePath'),('/etc/hosts','HostsPath')):row(dest,'ext4','rw' if rw else 'ro',c[key])
    for dest in g.TMPFS:row(socket if dest=='/var/run/postgresql' else dest,'tmpfs','rw,nosuid,nodev')
    row('/proc/kcore','devtmpfs' if variant else 'tmpfs','rw','/dev/null' if variant else '/null')
    row('/proc/acpi','tmpfs','ro');row('/proc/asound','tmpfs','ro');row('/proc/sys','proc','ro')
    if variant:row('/dev/console','devtmpfs','rw','/console');row('/sys/fs/cgroup/cpu,cpuacct','cgroup','ro')
    return ''.join(rows).encode()
def metadata(raw):
    a={}
    for path,row in m.parse(raw,g).items():
        mode=stat.S_IFDIR|0o555;rdev=0;size=0;write=0;entries=-1
        if row['fs']=='tmpfs' and path in set(g.TMPFS)|{'/run/postgresql'}:mode=stat.S_IFDIR|(0o700 if path=='/root' else 0o1777);write=1
        if path in g.NETWORK_FILES:mode=stat.S_IFREG|0o644;write=int('rw' in row['opts']);size=100
        if path in ('/proc/kcore',*m.DEVICES):mode=stat.S_IFCHR|0o666;rdev=m.DEVICES.get(path,259);write=1
        if path in ('/proc/acpi','/proc/asound'):entries=0
        a[path]=dict(mode=mode,uid=0,gid=0,nlink=1,rdev=rdev,size=size,writable=write,symlink=0,entries=entries)
    b=copy.deepcopy(a)
    for path in b:
        if path=='/root' or path in g.NETWORK_FILES:b[path]['writable']=0
    return {'root':a,'postgres':b}
def evaluate(raw=None,c=None,socket='/var/run/postgresql',meta=None):
    raw=mountinfo() if raw is None else raw
    return g.effective_policy(raw,socket,fixture() if c is None else c,metadata(raw) if meta is None else meta)
class FixtureGuards(unittest.TestCase):
    def setUp(self):g.reset();g.probe.RUNTIME_IMAGE_ID=g.probe.IMAGE['config_digest']
    def test_legacy_empty_mounts_with_full_proof(self):g.declared_policy(fixture());self.assertEqual(5,evaluate()['effective_tmpfs_verified'])
    def test_metadata_required(self):
        with self.assertRaises(g.probe.ProbeFailure):g.effective_policy(mountinfo())
    def test_generated_rw_and_ro(self):
        for rw in (True,False):self.assertEqual(3 if rw else 0,evaluate(mountinfo(rw=rw))['docker_owned_generated_files_rw'])
    def test_system_mask_and_cgroup_variants(self):self.assertEqual(0,evaluate(mountinfo(variant=True))['unapproved_mounts'])
    def test_inaccessible_readonly_mask(self):
        raw=mountinfo();meta=metadata(raw)
        for user in meta:meta[user]['/proc/acpi'].update(mode=stat.S_IFDIR,entries=-2,writable=0)
        evaluate(raw,meta=meta)
        for user in meta:meta[user]['/proc/acpi']['mode']=stat.S_IFDIR|0o555
        with self.assertRaises(g.probe.ProbeFailure):evaluate(raw,meta=meta)
    def test_bad_null_and_nonempty_mask(self):
        raw=mountinfo(variant=True)
        for target,field in (('/proc/kcore','rdev'),('/proc/acpi','entries')):
            meta=metadata(raw)
            for user in meta:meta[user][target][field]=1
            with self.assertRaises(g.probe.ProbeFailure):evaluate(raw,meta=meta)
    def test_generated_source_and_file_identity(self):
        raw=mountinfo(rw=True);c=fixture();c['HostsPath']='/synthetic/other/hosts'
        with self.assertRaises(g.probe.ProbeFailure):evaluate(raw,c=c)
        for field,value in (('mode',stat.S_IFREG|0o666),('symlink',1),('nlink',2),('uid',9)):
            meta=metadata(raw)
            for user in meta:meta[user]['/etc/hosts'][field]=value
            with self.assertRaises(g.probe.ProbeFailure):evaluate(raw,meta=meta)
    def test_postgres_write_and_readonly_mismatch(self):
        for target,user in (('/etc/hosts','postgres'),('/','root')):
            raw=mountinfo(rw=True);meta=metadata(raw);meta[user][target]['writable']=1
            with self.assertRaises(g.probe.ProbeFailure):evaluate(raw,meta=meta)
    def test_sensitive_unknown_targets(self):
        for target in ('/run/secrets','/root/.ssh','/var/run/docker.sock','/sys/fs/cgroup/../escape'):
            raw=mountinfo()+f'999 0 0:2 /synthetic {target} ro - ext4 synthetic ro\n'.encode()
            with self.assertRaises(g.probe.ProbeFailure):evaluate(raw)
    def test_declared_bind_devices_namespace_options(self):
        for key,value in (('Binds',['synthetic:/root:ro']),('Mounts',[{}]),('VolumesFrom',['synthetic']),('Devices',[{}]),('CgroupnsMode','host'),('Tmpfs',{})):
            c=fixture();c['HostConfig'][key]=value
            with self.assertRaises(g.probe.ProbeFailure):g.declared_policy(c)
    def test_missing_fs_flags_duplicates(self):
        raw=mountinfo()
        for bad in (b''.join(x for x in raw.splitlines(True) if b' /root ' not in x),raw.replace(b'/root rw,nosuid,nodev - tmpfs',b'/root rw,nosuid,nodev - ext4'),raw.replace(b'/root rw,nosuid,nodev',b'/root rw,nosuid'),raw+raw.splitlines(True)[0]):
            with self.assertRaises(g.probe.ProbeFailure):evaluate(bad)
    def test_socket_alias(self):
        evaluate(mountinfo('/run/postgresql'),socket='/run/postgresql')
        with self.assertRaises(g.probe.ProbeFailure):evaluate(mountinfo('/run/other'),socket='/run/other')
    def test_malformed(self):
        for raw in (b'',b'secret',b'1 0 0:1 / / ro - overlay\n'):
            with self.assertRaises(g.probe.ProbeFailure):evaluate(raw)
    def test_first_failure_closed_and_latched(self):
        with patch.object(g.probe,'validate_docker'),patch.object(g.subprocess,'run',return_value=subprocess.CompletedProcess([],125,b'SYNTHETIC_SECRET',b'SYNTHETIC_SECRET')):
            try:g.command(['docker','create'],'FIXTURE_CREATE')
            except g.probe.ProbeFailure as e:r=g.record_failure(e)
        self.assertEqual(125,r['last_command_exit_code']);g.stage('FINAL_CLEANUP');self.assertEqual(r,g.record_failure(RuntimeError('SYNTHETIC_SECRET')));self.assertNotIn('SECRET',json.dumps(r))
    def test_timeout(self):
        with patch.object(g.probe,'validate_docker'),patch.object(g.subprocess,'run',side_effect=subprocess.TimeoutExpired(['SYNTHETIC_SECRET'],1)):
            try:g.command(['docker','start'],'FIXTURE_START')
            except g.probe.ProbeFailure as e:r=g.record_failure(e)
        self.assertEqual('SUBPROCESS_TIMEOUT',r['reason']);self.assertEqual('UNKNOWN',r['last_command_exit_code'])
    def test_perl_failure_is_no_database_phase(self):
        calls=[]
        def fake(argv,phase,**kwargs):
            calls.append(phase)
            if phase=='RUNTIME_INOTIFY_CAPABILITY':g.fail('RUNTIME_CAPABILITY_FAILED')
            return (b'Uid:\t0 0 0 0\n' if '--user' in argv and argv[argv.index('--user')+1]=='root' else b'Uid:\t999 999 999 999\n')+b'CapEff:\t0\nNoNewPrivs:\t1\n' if phase=='RUNTIME_PRIVILEGES' else b''
        with self.assertRaises(g.probe.ProbeFailure):runtime.capabilities(CID,fake,g.fail)
        self.assertNotIn('FIXTURE_INITDB',calls)
    def test_capability_both_users(self):
        calls=[]
        def fake(argv,phase,**kwargs):
            calls.append(phase)
            if phase=='RUNTIME_PRIVILEGES':return (b'Uid:\t0 0 0 0\n' if '--user' in argv and argv[argv.index('--user')+1]=='root' else b'Uid:\t999 999 999 999\n')+b'CapEff:\t0\nNoNewPrivs:\t1\n'
            return b'INOTIFY_CAPABILITY_OK\n' if phase=='RUNTIME_INOTIFY_CAPABILITY' else b'NETWORK_ISOLATION_OK\n' if phase=='RUNTIME_NETWORK' else b''
        self.assertTrue(runtime.capabilities(CID,fake,g.fail)['no_database_started']);self.assertEqual(2,calls.count('RUNTIME_INOTIFY_CAPABILITY'))
    def test_stderr_on_success_still_rejected(self):
        with patch.object(g.probe,'validate_docker'),patch.object(g.subprocess,'run',return_value=subprocess.CompletedProcess([],0,b'',b'SYNTHETIC_SECRET')):
            with self.assertRaises(g.probe.ProbeFailure) as e:g.command(['docker','start'],'FIXTURE_START')
        self.assertEqual('SUBPROCESS_STDERR',e.exception.code)
    def test_full_runtime_proof_before_initdb(self):
        from pathlib import Path
        import tempfile,io,contextlib
        calls=[];raw=mountinfo('/run/postgresql',rw=True,variant=True);meta=metadata(raw)
        def fake(argv,phase,timeout=5,input=None):
            calls.append(phase)
            if phase=='FIXTURE_CREATE':return CID.encode()
            if phase=='FIXTURE_INSPECT':return json.dumps([fixture()]).encode()
            if phase=='FIXTURE_INSPECT_RUNNING':
                current=fixture();current['State']={'Running':True};return json.dumps([current]).encode()
            if phase in ('FIXTURE_PRIVILEGES','RUNTIME_PRIVILEGES'):return (b'Uid:\t0 0 0 0\n' if '--user' in argv and argv[argv.index('--user')+1]=='root' else b'Uid:\t999 999 999 999\n')+b'CapEff:\t0\nNoNewPrivs:\t1\n'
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
        out=io.StringIO()
        with tempfile.TemporaryDirectory() as temp:
            (Path(temp)/'home').mkdir()
            with patch.dict(g.os.environ,{'HOME':str(Path(temp)/'home'),'PROBE_LEDGER':str(Path(temp)/'owned-containers.txt')}),patch.object(g,'command',side_effect=fake),contextlib.redirect_stdout(out):g.create_cluster('trust')
        g.probe.OWNED.discard(CID)
        self.assertLess(max(i for i,p in enumerate(calls) if p.startswith('RUNTIME_')),calls.index('FIXTURE_INITDB'))
        runtime=next(line for line in out.getvalue().splitlines() if line.startswith('RUNTIME_PREFLIGHT_EVIDENCE='))
        self.assertTrue(json.loads(runtime.split('=',1)[1])['no_database_started'])
    def test_main_early_failure_retains_closed_stage(self):
        import contextlib,io,os,tempfile
        from pathlib import Path
        def bad(auth):g.stage('RUNTIME_INOTIFY_CAPABILITY');g.fail('RUNTIME_CAPABILITY_FAILED')
        pre={'passed':True,'image':g.probe.IMAGE['image'],'profile':'restricted_present_warning_present','saved_config_digest':g.probe.IMAGE['config_digest'],'runtime_image_id':g.probe.IMAGE['config_digest']}
        out=io.StringIO()
        with tempfile.TemporaryDirectory() as temp:
            path=Path(temp)/'preflight.json';path.write_text(json.dumps(pre))
            with patch.dict(os.environ,{'PROBE_PREFLIGHT':str(path)},clear=True),patch.object(f.sys,'platform','linux'),patch.object(f.os,'geteuid',return_value=1000,create=True),patch.object(f.sys,'addaudithook'),patch.object(f,'create',side_effect=bad),contextlib.redirect_stdout(out):
                with self.assertRaises(g.probe.ProbeFailure):f.main()
        e=json.loads(out.getvalue().split('=',1)[1]);self.assertEqual([],e['cases']);self.assertEqual('RUNTIME_INOTIFY_CAPABILITY',e['framework_failure']['stage'])
    def test_canary_cross_file_access(self):
        for spec in f.expected_cases():
            if not spec['mode'].startswith('DEFAULT'):continue
            a=f.expected_outcome(spec);a.update(pgpass_open=0,pgpass_access=0,service_open=0,service_access=0)
            a['pgpass_open' if spec['mode']=='DEFAULT_PASS_CANARY' else 'service_open']=1;f.verify(spec,a)
            a['service_access' if spec['mode']=='DEFAULT_PASS_CANARY' else 'pgpass_access']=1
            with self.assertRaises(g.probe.ProbeFailure):f.verify(spec,a)
if __name__=='__main__':unittest.main()
