"""Diagnostic-only owned-container sampling. No initdb, SQL or DB connection."""
from pathlib import Path
import json,os,re,sys
import probe
import fixture_guard as guard
import mount_policy
import runtime_probe

ACCESS=r'''
use strict; use warnings;
my $role=shift(@ARGV);
die "IDENTITY_FAILED\n" unless ($role eq 'ROOT' && $< == 0 && $> == 0) || ($role eq 'NONROOT' && $< > 0 && $> == $<);
print "IDENTITY_OK\n";
my $index=0;
for my $path (@ARGV) {
 my $mode=(-w $path)?1:0;
 my $name=$path."\0"; $!=0;
 my $rc=syscall(439,-100,$name,2,512); my $error=0+$!;
 die "SYSCALL_RESULT_FAILED\n" unless $rc==0 || $rc==-1;
 print join(' ',$index++,$mode,$rc,$error)."\n";
}
'''
ERRORS={0:'NONE',1:'EPERM',2:'ENOENT',13:'EACCES',22:'EINVAL',30:'EROFS',38:'ENOSYS'}
def classify(mode,rc,error,readonly):
    if type(mode) is not int or mode not in (0,1) or type(rc) is not int or rc not in (0,-1) or type(error) is not int:guard.fail('RUNTIME_METADATA_INVALID')
    if rc==0 and error!=0:guard.fail('RUNTIME_METADATA_INVALID')
    if rc==-1 and error not in (1,2,13,22,30,38):return 'UNKNOWN'
    if error in (22,38):return 'KERNEL_CHECK_UNAVAILABLE'
    if error==2:return 'OBJECT_DISAPPEARED'
    if rc==0 and readonly:return 'READONLY_KERNEL_ALLOWED_ANOMALY'
    if mode==1 and rc==-1:return 'MODE_BITS_ALLOW_KERNEL_DENIES'
    if mode==0 and rc==0:return 'MODE_BITS_DENY_KERNEL_ALLOWS'
    return 'AGREE_ALLOW' if rc==0 else 'AGREE_DENY'

def checked_identity(raw,role):
    uid=re.search(rb'^Uid:\s*(\d+)\s+(\d+)\s+(\d+)\s+(\d+)\s*$',raw,re.M)
    cap=re.search(rb'^CapEff:\s*([0-9a-fA-F]+)\s*$',raw,re.M)
    nnp=re.search(rb'^NoNewPrivs:\s*([01])\s*$',raw,re.M)
    if not(uid and cap and int(cap[1],16)==0 and nnp and nnp[1]==b'1'):guard.fail('RUNTIME_PRIVILEGES_FAILED')
    ids=list(map(int,uid.groups()))
    if len(set(ids))!=1 or (role=='ROOT' and ids[0]!=0) or (role=='NONROOT' and ids[0]<=0):guard.fail('RUNTIME_PRIVILEGES_FAILED')
    return {'uid_role_confirmed':True,'real_effective_saved_fs_uids_equal':True,'zero_effective_capabilities':True,'no_new_privileges':True}

def parse(raw,targets,rows):
    lines=raw.splitlines()
    if not lines or lines[0]!=b'IDENTITY_OK' or len(lines)!=len(targets)+1:guard.fail('RUNTIME_METADATA_INVALID')
    result=[]
    for i,line in enumerate(lines[1:]):
        parts=line.split()
        if len(parts)!=4 or any(not p.lstrip(b'-').isdigit() for p in parts):guard.fail('RUNTIME_METADATA_INVALID')
        index,mode,rc,error=map(int,parts)
        if index!=i:guard.fail('RUNTIME_METADATA_INVALID')
        path,category=targets[i];readonly='ro' in rows[path]['opts']
        result.append({'object_class':category,'mount_readonly':readonly,'legacy_mode_bit_write':bool(mode),
         'kernel_effective_write':'ALLOWED' if rc==0 else 'DENIED' if error in (1,13,30) else 'UNKNOWN',
         'kernel_error':ERRORS.get(error,'UNKNOWN'),'difference':classify(mode,rc,error,readonly)})
    return result

def forbidden_db_audit(event,args):
    if event=='subprocess.Popen':
        argv=args[1]
        if any(re.search(r'\b(initdb|pg_ctl|postgres|psql)\b',a) for a in argv[2:] if isinstance(a,str)):
            # Docker --user=postgres and image name are not executable DB calls.
            start=argv.index('exec')+1 if 'exec' in argv else len(argv)
            if 'exec' in argv:
                cid_index=next((i for i in range(start,len(argv)) if argv[i] in probe.OWNED),len(argv))
                if any(re.search(r'\b(initdb|pg_ctl|postgres|psql)\b',str(a)) for a in argv[cid_index+1:]):guard.fail('UNKNOWN')

def main():
    guard.reset();guard.stage('BOOTSTRAP')
    if sys.platform!='linux' or os.geteuid()==0:guard.fail('NONROOT_LINUX_REQUIRED')
    allowed={'PATH','HOME','DOCKER_CONFIG','TMPDIR','PYTHONDONTWRITEBYTECODE','LC_CTYPE','PROBE_LEDGER','PROBE_PREFLIGHT'}
    if set(os.environ)-allowed:guard.fail('HOST_ENV_NOT_CLEAN')
    pre=json.loads(Path(os.environ['PROBE_PREFLIGHT']).read_text())
    if not(pre['passed'] is True and pre['image']==probe.IMAGE['image'] and pre['saved_config_digest']==probe.IMAGE['config_digest']):guard.fail('FACTOR_PREFLIGHT_FAILED')
    probe.HOST_ENV=dict(os.environ);probe.RUNTIME_IMAGE_ID=pre['runtime_image_id']
    sys.addaudithook(probe.audit);sys.addaudithook(forbidden_db_audit)
    output={'diagnostic_state':'FAILED','qualified_for_database':False,'database_invoked':False,'users':[]}
    try:
        argv=['docker','create','--platform=linux/amd64','--pull=never','--network=none','--ipc=private','--read-only','--cgroupns=private','--cap-drop=ALL','--security-opt=no-new-privileges','--user=postgres','--workdir=/','--pids-limit=64','--memory=512m','--label','synthetic-pg-probe=1']
        for dest,opts in guard.TMPFS.items():argv+=['--tmpfs',dest+':'+opts]
        argv+=['--env','PGDATA='+probe.DATA,'--entrypoint','/bin/sleep',probe.IMAGE['image'],'600']
        cid=guard.command(argv,'FIXTURE_CREATE').decode().strip()
        if not re.fullmatch('[0-9a-f]{64}',cid):guard.fail('FIXTURE_CONTAINER_ID_INVALID')
        probe.OWNED.add(cid)
        ledger=Path(os.environ['PROBE_LEDGER'])
        if ledger.name!='owned-containers.txt' or ledger.parent.resolve()!=Path(os.environ['HOME']).resolve().parent:guard.fail('OWNERSHIP_LEDGER_LOCATION_INVALID')
        with ledger.open('a',encoding='ascii') as h:h.write(cid+'\n')
        inspection=json.loads(guard.command(['docker','inspect',cid],'FIXTURE_INSPECT'))[0]
        guard.declared_policy(inspection)
        guard.command(['docker','start',cid],'FIXTURE_START')
        runtime_probe.capabilities(cid,guard.command,guard.fail)
        socket=guard.command(probe.owned_exec(cid,['readlink','-f','--',probe.SOCKET]),'FIXTURE_SOCKET_PATH').decode().strip()
        raw=guard.command(probe.owned_exec(cid,['cat','/proc/self/mountinfo']),'FIXTURE_MOUNTINFO')
        rows=mount_policy.parse(raw,guard);_,masks,readonly=mount_policy.allowed(rows,inspection,socket,guard)
        targets=[]
        for path in sorted(rows):
            category=('ROOT_DIRECTORY' if path=='/' else 'TMPFS_WRITE_CONTROL' if path=='/tmp' else 'DOCKER_GENERATED_ETC' if path in guard.NETWORK_FILES else 'SYS_DIRECTORY' if path=='/sys' else 'CGROUP_DIRECTORY' if path.startswith('/sys/fs/cgroup') else 'DECLARED_READONLY_KERNEL' if path in readonly else None)
            if category:targets.append((path,category))
        for user,role in (('root','ROOT'),('postgres','NONROOT')):
            status=guard.command(probe.owned_exec(cid,['cat','/proc/self/status'],user=user),'RUNTIME_PRIVILEGES')
            identity=checked_identity(status,role)
            raw=guard.command(probe.owned_exec(cid,['/usr/bin/perl','-e',ACCESS,'--',role,*[p for p,c in targets]],user=user),'RUNTIME_PERMISSION_METADATA')
            output['users'].append({'role':role,'identity':identity,'comparisons':parse(raw,targets,rows)})
        output['diagnostic_state']='CAPTURED_NOT_A_DATABASE_GATE'
    except Exception as error:
        output['failure']=guard.record_failure(error);raise
    finally:
        for cid in list(probe.OWNED):
            try:guard.command(['docker','rm','-f',cid],'FINAL_CLEANUP');probe.OWNED.remove(cid)
            except Exception as error:output['diagnostic_state']='FAILED';output['cleanup_failure']=guard.record_failure(error)
        output['remaining_owned_containers']=len(probe.OWNED)
        output['command_exit_codes']=list(guard.HISTORY)
        print('PERMISSION_FORENSICS_EVIDENCE='+json.dumps(output,sort_keys=True))
    if probe.OWNED:guard.fail('FACTOR_CLEANUP_FAILED')

if __name__=='__main__':
    try:main()
    except Exception as error:
        print('PERMISSION_FORENSICS_FAILED='+json.dumps(guard.record_failure(error),sort_keys=True),file=sys.stderr);raise SystemExit(1)
