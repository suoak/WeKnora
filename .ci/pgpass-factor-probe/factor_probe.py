"""Single-variable file-option experiment on new synthetic clusters only."""
import hashlib
import json
import os
from pathlib import Path
import re
import select
import subprocess
import sys
import time
from unittest.mock import patch
import probe
import client_diagnostic as client

HERE=Path(__file__).resolve().parent
NULL='/dev/null'
NOFILE='/proc/self/fd/-1'
MODES={'NN':(NULL,NULL),'AN':(NOFILE,NULL),'NA':(NULL,NOFILE),'AA':(NOFILE,NOFILE)}
BASE_ARGV=probe.client_argv
BASE_COMMAND=probe.command

def argv_for(cid,user,mode,method):
    if user not in ('root','postgres') or mode not in (*MODES,'DEFAULT_PASS_CANARY','DEFAULT_SERVICE_CANARY'):
        raise probe.ProbeFailure('FACTOR_ARGUMENT_INVALID')
    argv=BASE_ARGV(cid,{'user':user,'env':'clean_restricted','cwd':'/'})
    p,s=MODES.get(mode,(NOFILE,NULL))
    argv=[('PGPASSFILE='+p if x=='PGPASSFILE='+NULL else 'PGSERVICEFILE='+s if x=='PGSERVICEFILE='+NULL else x) for x in argv]
    if mode=='DEFAULT_PASS_CANARY':
        argv=[x for x in argv if not x.startswith('PGPASSFILE=')]
    if mode=='DEFAULT_SERVICE_CANARY':
        argv=[x for x in argv if not x.startswith('PGSERVICEFILE=')]
        argv.insert(argv.index('psql'),'PGSERVICE=synthetic_canary')
    if method=='direct':argv+=['-c','']
    elif method!='protocol':raise probe.ProbeFailure('FACTOR_METHOD_INVALID')
    return argv

def factor_policy(cid):
    c=json.loads(BASE_COMMAND(['docker','inspect',cid]))[0];h=c['HostConfig']
    ids={probe.IMAGE['config_digest'],probe.IMAGE['image'].rsplit('@',1)[1]}
    if not (probe.RUNTIME_IMAGE_ID in ids and c['Image'] in ids and h['NetworkMode']=='none' and h['ReadonlyRootfs'] and not h['Privileged']
            and h['IpcMode']=='private' and h['PidMode']=='' and h['PortBindings'] in ({},None)
            and h['PidsLimit']==64 and h['Memory']==536870912 and c['Config']['User']=='postgres'
            and not h.get('CapAdd') and 'ALL' in [x.upper() for x in h['CapDrop']]
            and any(x.startswith('no-new-privileges') for x in h['SecurityOpt'])
            and set(h['Tmpfs'])=={'/tmp',probe.SOCKET,'/var/lib/postgresql/data','/root','/var/lib/postgresql'}
            and {m['Destination'] for m in c['Mounts']}==set(h['Tmpfs'])
            and all(m['Type']=='tmpfs' for m in c['Mounts'])):
        raise probe.ProbeFailure('FACTOR_FIXTURE_POLICY_FAILED')
    return {'network':'none','host_binds':0,'host_ports':0,'root_read_only':True,
            'synthetic_home_tmpfs':True,'capabilities_dropped':True}

def create(auth):
    def modified_command(argv,*args,**kwargs):
        if argv[1]=='create':
            i=argv.index(probe.IMAGE['image'])
            argv=argv[:i]+['--tmpfs','/root:rw,nosuid,nodev,mode=0700,size=1m',
                           '--tmpfs','/var/lib/postgresql:rw,nosuid,nodev,mode=1777,size=1m']+argv[i:]
        return BASE_COMMAND(argv,*args,**kwargs)
    with patch.object(probe,'command',side_effect=modified_command),patch.object(probe,'inspect_policy',side_effect=factor_policy):
        cid,policy,versions=probe.create_cluster(auth)
    probe.command(probe.owned_exec(cid,['/bin/sh','-ceu','test ! -e /proc/self/fd/-1; test ! -L /proc/self/fd/-1; test -x /usr/bin/perl']))
    for user,home in (('root','/root'),('postgres','/var/lib/postgresql')):
        actual=probe.command(probe.owned_exec(cid,['/usr/bin/perl','-e','print((getpwuid($<))[7])'],user=user)).decode('ascii')
        if actual!=home:raise probe.ProbeFailure('SYNTHETIC_HOME_MISMATCH')
    script=(HERE/'watch_defaults.pl').read_bytes()
    cmd=['docker','exec','-i','--user','root',cid,'/bin/sh','-ceu','cat > /tmp/watch_defaults.pl; chmod 0444 /tmp/watch_defaults.pl']
    result=subprocess.run(cmd,input=script,capture_output=True,timeout=5,env=probe.HOST_ENV)
    if result.returncode:raise probe.ProbeFailure('WATCHER_INSTALL_FAILED')
    for user,home in (('root','/root'),('postgres','/var/lib/postgresql')):
        # All content is a public, invalid canary in a brand-new memory-only home.
        setup="printf '%s\\n' '*:*:*:*:SYNTHETIC_INVALID_CANARY' > "+home+"/.pgpass; printf '%s\\n' 'INVALID_SYNTHETIC_SERVICE' > "+home+"/.pg_service.conf; chmod 0600 "+home+"/.pgpass "+home+"/.pg_service.conf"
        probe.command(probe.owned_exec(cid,['/bin/sh','-ceu',setup],user=user))
    return cid,policy,versions

class Watcher:
    def __init__(self,cid,user):
        home='/root' if user=='root' else '/var/lib/postgresql'
        self.process=subprocess.Popen(['docker','exec','-i','--user',user,cid,'/usr/bin/perl','/tmp/watch_defaults.pl',home+'/.pgpass',home+'/.pg_service.conf'],stdin=subprocess.PIPE,stdout=subprocess.PIPE,stderr=subprocess.PIPE,bufsize=0,env=probe.HOST_ENV)
        try:
            if self.line()!='READY':raise probe.ProbeFailure('WATCHER_NOT_READY')
            self.send('RESET')
            if self.line()!='RESET':raise probe.ProbeFailure('WATCHER_RESET_FAILED')
        except Exception:
            self.process.kill();self.process.wait(timeout=.5)
            raise probe.ProbeFailure('WATCHER_START_FAILED') from None
    def line(self):
        data=b'';deadline=time.monotonic()+3
        while not data.endswith(b'\n'):
            ready,_,_=select.select([self.process.stdout,self.process.stderr],[],[],max(0,deadline-time.monotonic()))
            if not ready or self.process.stderr in ready:raise probe.ProbeFailure('WATCHER_PROTOCOL_FAILED')
            chunk=os.read(self.process.stdout.fileno(),1)
            if not chunk or len(data)>128:raise probe.ProbeFailure('WATCHER_PROTOCOL_FAILED')
            data+=chunk
        return data.decode('ascii').strip()
    def send(self,value):
        self.process.stdin.write(value.encode()+b'\n');self.process.stdin.flush()
    def snapshot(self):
        self.send('SNAPSHOT');parts=self.line().split()
        if len(parts)!=4 or any(not x.isdigit() or int(x)>1000000 for x in parts):
            raise probe.ProbeFailure('WATCHER_COUNTS_INVALID')
        return dict(zip(('pgpass_open','pgpass_access','service_open','service_access'),map(int,parts)))
    def close(self):
        try:
            self.send('QUIT');out,err=self.process.communicate(timeout=.5)
            if self.process.returncode or out or err:raise probe.ProbeFailure('WATCHER_CLEANUP_FAILED')
        except Exception:
            self.process.kill();self.process.wait(timeout=.5)
            raise probe.ProbeFailure('WATCHER_CLEANUP_FAILED') from None

def one(cid,user,mode,method):
    observer=Watcher(cid,user)
    warning=False
    try:
        if method=='direct':
            p=subprocess.Popen(argv_for(cid,user,mode,method),stdin=subprocess.PIPE,stdout=subprocess.PIPE,stderr=subprocess.PIPE,bufsize=0,env=probe.HOST_ENV)
            try:out,err=p.communicate(input=b'',timeout=3)
            except Exception:
                p.kill();p.wait(timeout=.5);raise probe.ProbeFailure('DIRECT_CLIENT_FAILED') from None
            if out:raise probe.ProbeFailure('DIRECT_OUTPUT_UNEXPECTED')
            warning=bool(re.search(rb'(?m)^WARNING:',err))
            lower=err.lower()
            subtype=('NO_PASSWORD_SUPPLIED' if b'no password supplied' in lower else
                     'PASSWORD_AUTH_FAILED' if b'password authentication failed' in lower else
                     'SERVICE_FILE_ERROR' if b'service' in lower and (b'syntax' in lower or b'not found' in lower) else 'UNKNOWN')
            result={'status':'observed' if p.returncode==0 and not err else 'stopped',
                    'reason':'NONEMPTY_STDERR' if err else 'NONE' if p.returncode==0 else 'CLIENT_EXIT_NONZERO',
                    'exit_code':p.returncode,'stderr_present':bool(err),'warning_present':warning,
                    'safe_category':client.classify_client_stderr(err)[0],'auth_subtype':subtype,
                    'phase':'CLIENT_EXIT','connection_command_complete':p.returncode==0,
                    'connection_established':'CONFIRMED' if p.returncode==0 else 'UNKNOWN'}
        else:
            read=os.read
            def monitor(fd,count):
                nonlocal warning
                raw=read(fd,count);warning|=bool(re.search(rb'(?m)^WARNING:',raw));return raw
            with patch.object(probe,'client_argv',side_effect=lambda c,s:argv_for(c,user,mode,'protocol')),patch.object(probe.os,'read',side_effect=monitor):
                actual=probe.probe(cid,client,{'user':user,'env':'clean_restricted','cwd':'/'})
            result={'status':actual['status'],'reason':actual['reason'],
                    'exit_code':actual['client_exit_code_before_cleanup'],'warning_present':warning,
                    'stderr_present':actual['diagnostics']['stderr_seen'],
                    'safe_category':actual['diagnostics']['stderr_category'],'auth_subtype':'UNKNOWN',
                    'phase':actual['phase'],'first_begin_echo_confirmed':actual['first_begin_echo_confirmed'],
                    'echo_confirmed_count':actual['echo_confirmed_count'],'diagnostics':actual['diagnostics']}
        result.update(observer.snapshot())
        return result
    finally:observer.close()

def expected_cases():
    rows=[]
    for user in ('root','postgres'):
        for mode in MODES:
            for method in ('direct','protocol'):
                rows.append({'auth':'trust','user':user,'mode':mode,'method':method})
        for mode in ('NN','AN','DEFAULT_PASS_CANARY','DEFAULT_SERVICE_CANARY'):
            methods=('direct',) if mode.startswith('DEFAULT') else ('direct','protocol')
            for method in methods:rows.append({'auth':'scram-sha-256','user':user,'mode':mode,'method':method})
    assert len(rows)==28
    return rows

def expected_outcome(spec):
    mode,method=spec['mode'],spec['method']
    canary=mode.startswith('DEFAULT')
    warning=not canary and MODES[mode][0]==NULL
    observed=spec['auth']=='trust' and not warning
    result={'status':'observed' if observed else 'stopped',
            'reason':'NONE' if observed else 'NONEMPTY_STDERR',
            'stderr_present':not observed,'warning_present':warning,
            'phase':'CLIENT_EXIT' if method=='direct' else 'COMPLETE' if observed else 'SCHEMA_BEGIN'}
    if method=='direct':
        result['exit_code']=0 if spec['auth']=='trust' else 2
        result['connection_command_complete']=spec['auth']=='trust'
        result['connection_established']='CONFIRMED' if spec['auth']=='trust' else 'UNKNOWN'
        result['auth_subtype']=('PASSWORD_AUTH_FAILED' if mode=='DEFAULT_PASS_CANARY' else
                                'SERVICE_FILE_ERROR' if canary else 'UNKNOWN' if spec['auth']=='trust' else 'NO_PASSWORD_SUPPLIED')
    else:
        result['echo_confirmed_count']=5 if observed else 0
        result['first_begin_echo_confirmed']=observed
    return result

def verify(spec,actual):
    expected=expected_outcome(spec)
    for key,value in expected.items():
        if key not in actual or type(actual[key]) is not type(value) or actual[key]!=value:
            raise probe.ProbeFailure('FACTOR_EXACT_CONTRACT_MISMATCH')
    mode,method=spec['mode'],spec['method']
    canary=mode.startswith('DEFAULT')
    if canary:
        index='pgpass_open' if mode=='DEFAULT_PASS_CANARY' else 'service_open'
        if actual[index]<1 or actual['status']!='stopped' or actual['exit_code']!=2:
            raise probe.ProbeFailure('CANARY_POSITIVE_CONTROL_FAILED')
        wanted='PASSWORD_AUTH_FAILED' if mode=='DEFAULT_PASS_CANARY' else 'SERVICE_FILE_ERROR'
        if actual['auth_subtype']!=wanted:raise probe.ProbeFailure('CANARY_RESPONSE_CONTROL_FAILED')
        return
    if any(actual[n]!=0 for n in ('pgpass_open','pgpass_access','service_open','service_access')):
        raise probe.ProbeFailure('DEFAULT_FILE_ACCESS_DETECTED')
    warning=MODES[mode][0]==NULL
    observed=spec['auth']=='trust' and not warning
    if actual['warning_present'] is not warning or actual['status']!=('observed' if observed else 'stopped'):
        raise probe.ProbeFailure('FACTOR_OUTCOME_MISMATCH')
    if actual['reason']!=('NONE' if observed else 'NONEMPTY_STDERR'):
        raise probe.ProbeFailure('FACTOR_REASON_MISMATCH')
    if method=='direct':
        if actual['exit_code']!=(0 if spec['auth']=='trust' else 2):raise probe.ProbeFailure('FACTOR_EXIT_MISMATCH')
        if spec['auth']!='trust' and actual['auth_subtype']!='NO_PASSWORD_SUPPLIED':raise probe.ProbeFailure('PASSWORD_NOT_SUPPLIED_UNPROVEN')
    else:
        if actual['phase']!=('COMPLETE' if observed else 'SCHEMA_BEGIN') or actual['echo_confirmed_count']!=(5 if observed else 0):
            raise probe.ProbeFailure('FACTOR_PROTOCOL_BOUNDARY_MISMATCH')

def main():
    if sys.platform!='linux' or os.geteuid()==0:raise probe.ProbeFailure('NONROOT_LINUX_REQUIRED')
    pre=json.loads(Path(os.environ['PROBE_PREFLIGHT']).read_text(encoding='ascii'))
    if not(pre.get('passed') is True and pre.get('image')==probe.IMAGE['image'] and pre.get('profile')=='restricted_present_warning_present' and pre.get('saved_config_digest')==probe.IMAGE['config_digest']):
        raise probe.ProbeFailure('FACTOR_PREFLIGHT_FAILED')
    if set(os.environ)-{'PATH','HOME','DOCKER_CONFIG','TMPDIR','PYTHONDONTWRITEBYTECODE','LC_CTYPE','PROBE_LEDGER','PROBE_PREFLIGHT'}:
        raise probe.ProbeFailure('HOST_ENV_NOT_CLEAN')
    probe.HOST_ENV=dict(os.environ);probe.RUNTIME_IMAGE_ID=pre['runtime_image_id']
    sys.addaudithook(probe.audit)
    declared=expected_cases()
    if json.loads((HERE/'FACTOR_EXPECTATIONS.json').read_text())!=[dict(spec=s,expected=expected_outcome(s)) for s in declared]:raise probe.ProbeFailure('FACTOR_DECLARATIONS_CHANGED')
    evidence={'suite_status':'FAILED','cases':[],'fixtures':[],
              'expectations_sha256':hashlib.sha256((HERE/'FACTOR_EXPECTATIONS.json').read_bytes()).hexdigest(),
              'production_cause_claimed':False,'default_files_synthetic':True}
    seen=set()
    try:
        for auth in ('trust','scram-sha-256'):
            cid,policy,versions=create(auth)
            evidence['fixtures'].append(dict(auth=auth,policy=policy,versions=versions))
            for spec in declared:
                if spec['auth']!=auth:continue
                k='/'.join(spec[n] for n in ('auth','user','mode','method'))
                if k in seen:raise probe.ProbeFailure('FACTOR_DUPLICATE')
                actual=one(cid,spec['user'],spec['mode'],spec['method'])
                seen.add(k);evidence['cases'].append(dict(key=k,execution_state='EXECUTED',skipped=False,**actual))
                verify(spec,actual)
            probe.command(probe.owned_exec(cid,['pg_ctl','-D',probe.DATA,'status']))
            probe.command(['docker','rm','-f',cid]);probe.OWNED.remove(cid)
        if len(seen)!=28:raise probe.ProbeFailure('FACTOR_MISSING_CASES')
        evidence['suite_status']='PASSED'
    except Exception:
        evidence['suite_status']='FAILED'
        evidence['framework_failure']='FRAMEWORK_OR_CONTRACT_FAILURE'
        raise
    finally:
        for cid in list(probe.OWNED):
            try:probe.command(['docker','rm','-f',cid]);probe.OWNED.remove(cid)
            except Exception:evidence['suite_status']='FAILED'
        evidence['remaining_owned_containers']=len(probe.OWNED)
        print('PGPASS_FACTOR_EVIDENCE='+json.dumps(evidence,sort_keys=True))
    if probe.OWNED:raise probe.ProbeFailure('FACTOR_CLEANUP_FAILED')

if __name__=='__main__':
    try:main()
    except Exception:
        print('PGPASS_FACTOR_FRAMEWORK_FAILED',file=sys.stderr);raise SystemExit(1)
