"""Closed diagnostics and declared/effective mount validation for new fixtures."""
import json
import os
from pathlib import Path
import re
import subprocess
import probe
import runtime_probe
import mount_policy
import sys

TMPFS={
 '/tmp':'rw,exec,nosuid,nodev,mode=1777,size=64m',
 '/var/run/postgresql':'rw,nosuid,nodev,mode=1777,size=16m',
 '/var/lib/postgresql/data':'rw,nosuid,nodev,mode=1777,size=256m',
 '/root':'rw,nosuid,nodev,mode=0700,size=1m',
 '/var/lib/postgresql':'rw,nosuid,nodev,mode=1777,size=1m'}
STAGES=frozenset(('RUNTIME_PERL_PRESENCE','RUNTIME_PRIVILEGES','RUNTIME_INOTIFY_CAPABILITY','RUNTIME_PERMISSION_METADATA','UNKNOWN','BOOTSTRAP','PREFLIGHT','DECLARATIONS','FIXTURE_CREATE','FIXTURE_LEDGER',
 'FIXTURE_INSPECT','FIXTURE_DECLARED_POLICY','FIXTURE_START','FIXTURE_SOCKET_PATH','FIXTURE_MOUNTINFO','FIXTURE_EFFECTIVE_POLICY',
 'FIXTURE_UID','FIXTURE_PRIVILEGES','FIXTURE_INITDB','FIXTURE_SERVER_START','FIXTURE_CREATE_TABLE',
 'FIXTURE_AUTH_STOP','FIXTURE_AUTH_CONFIG','FIXTURE_AUTH_START','FIXTURE_VERSION',
 'FIXTURE_PERL_SENTINEL','FIXTURE_HOME','FIXTURE_WATCHER_INSTALL','FIXTURE_CANARY_SETUP',
 'CASE_OBSERVE','CASE_CONTRACT','FIXTURE_STATUS','FIXTURE_REMOVE','FINAL_CLEANUP','COMPLETE'))
REASONS=frozenset(('RUNTIME_CAPABILITY_FAILED','RUNTIME_METADATA_INVALID','RUNTIME_DECLARATION_UNKNOWN','RUNTIME_MOUNT_TARGET_UNKNOWN','RUNTIME_PROOF_REQUIRED','RUNTIME_SOURCE_UNCONFIRMED','RUNTIME_PERMISSION_MISMATCH','RUNTIME_DEVICE_UNCONFIRMED','RUNTIME_MASK_UNCONFIRMED','UNKNOWN','SUBPROCESS_NONZERO','SUBPROCESS_TIMEOUT','SUBPROCESS_OS_ERROR',
 'FIXTURE_DECLARED_POLICY_FAILED','FIXTURE_EFFECTIVE_POLICY_FAILED','MOUNTINFO_INVALID',
 'FIXTURE_CONTAINER_ID_INVALID','OWNERSHIP_LEDGER_LOCATION_INVALID','RUNTIME_PRIVILEGES_FAILED',
 'LAB_VERSION_NOT_17_9','SYNTHETIC_HOME_MISMATCH','WATCHER_INSTALL_FAILED',
 'WATCHER_NOT_READY','WATCHER_RESET_FAILED','WATCHER_START_FAILED','WATCHER_PROTOCOL_FAILED',
 'WATCHER_COUNTS_INVALID','WATCHER_CLEANUP_FAILED','DIRECT_CLIENT_FAILED','DIRECT_OUTPUT_UNEXPECTED',
 'FACTOR_EXACT_CONTRACT_MISMATCH','CANARY_CROSS_ACCESS_DETECTED','CANARY_POSITIVE_CONTROL_FAILED','CANARY_RESPONSE_CONTROL_FAILED',
 'DEFAULT_FILE_ACCESS_DETECTED','FACTOR_OUTCOME_MISMATCH','FACTOR_REASON_MISMATCH','FACTOR_EXIT_MISMATCH',
 'PASSWORD_NOT_SUPPLIED_UNPROVEN','FACTOR_PROTOCOL_BOUNDARY_MISMATCH','FACTOR_DUPLICATE',
 'FACTOR_MISSING_CASES','FACTOR_CLEANUP_FAILED','FACTOR_PREFLIGHT_FAILED','HOST_ENV_NOT_CLEAN',
 'FACTOR_DECLARATIONS_CHANGED','NONROOT_LINUX_REQUIRED','HARNESS_UNEXPECTED_EXCEPTION',
 'CLIENT_CLEANUP_OR_SNAPSHOT_FAILED','UNEXPECTED_PIPE_CLOSURE','PIPE_EXIT_UNCONFIRMED','PIPE_EXIT_UNEXPECTED'))
STAGES=STAGES|frozenset(('RUNTIME_NETWORK',))
REASONS=REASONS|frozenset(('SUBPROCESS_STDERR','RUNTIME_ACCESS_UNAVAILABLE','RUNTIME_ACCESS_RESULT_UNKNOWN'))
REASONS=REASONS|frozenset(mount_policy.SOURCE_REASONS)
STATE={};FIRST_FAILURE=None;HISTORY=[]

def reset():
    global FIRST_FAILURE
    FIRST_FAILURE=None;HISTORY.clear();STATE.clear()
    STATE.update(stage='UNKNOWN',last_command_stage='UNKNOWN',last_command_exit_code='UNKNOWN',last_confirmed_stage='UNKNOWN')
reset()

def stage(value):
    STATE['stage']=value if value in STAGES else 'UNKNOWN'

def fail(code):
    raise probe.ProbeFailure(code if code in REASONS else 'UNKNOWN')

def record_failure(error):
    global FIRST_FAILURE
    if FIRST_FAILURE is None:
        reason=getattr(error,'code','UNKNOWN')
        FIRST_FAILURE=dict(STATE,reason=reason if reason in REASONS else 'UNKNOWN')
    return dict(FIRST_FAILURE)

def command(argv,phase,timeout=5,input=None):
    stage(phase);STATE['last_command_stage']=STATE['stage'];STATE['last_command_exit_code']='UNKNOWN'
    probe.validate_docker(argv)
    try:
        r=subprocess.run(argv,input=input,capture_output=True,timeout=timeout,env=probe.HOST_ENV)
    except subprocess.TimeoutExpired:fail('SUBPROCESS_TIMEOUT')
    except OSError:fail('SUBPROCESS_OS_ERROR')
    rc=r.returncode
    if type(rc) is not int or not -255<=rc<=255:fail('SUBPROCESS_NONZERO')
    STATE['last_command_exit_code']=rc
    if len(HISTORY)>=64:fail('UNKNOWN')
    HISTORY.append({'stage':STATE['stage'],'exit_code':rc})
    if rc:fail('SUBPROCESS_NONZERO')
    if r.stderr:fail('SUBPROCESS_STDERR')
    STATE['last_confirmed_stage']=STATE['stage']
    return r.stdout

def declared_policy(c):
    stage('FIXTURE_DECLARED_POLICY');h=c['HostConfig'];mounts=c['Mounts']
    ids={probe.IMAGE['config_digest'],probe.IMAGE['image'].rsplit('@',1)[1]}
    valid=(probe.RUNTIME_IMAGE_ID in ids and c['Image'] in ids and h['NetworkMode']=='none'
      and h.get('CgroupnsMode')=='private' and h['ReadonlyRootfs'] is True and h['Privileged'] is False and h['IpcMode']=='private' and h['PidMode']==''
      and h['PortBindings'] in ({},None) and h['PidsLimit']==64 and h['Memory']==536870912
      and c['Config']['User']=='postgres' and not h.get('CapAdd')
      and 'ALL' in [x.upper() for x in h['CapDrop']]
      and any(x.startswith('no-new-privileges') for x in h['SecurityOpt'])
      and h['Tmpfs']==TMPFS and not h.get('Binds') and not h.get('Mounts') and not h.get('VolumesFrom')
      and not h.get('Devices') and not h.get('DeviceRequests')
      and len({m['Destination'] for m in mounts})==len(mounts)
      and all(m['Type']=='tmpfs' and m['Destination'] in TMPFS for m in mounts))
    if not valid:fail('FIXTURE_DECLARED_POLICY_FAILED')
    STATE['last_confirmed_stage']='FIXTURE_DECLARED_POLICY'
    return {'network':'none','host_binds':0,'host_ports':0,'root_read_only':True,
            'synthetic_home_tmpfs':True,'capabilities_dropped':True,'declared_tmpfs_count':5,
            'inspect_tmpfs_entries':len(mounts)}

SYSTEM={'/':('overlay',True),'/proc':('proc',False),'/dev':('tmpfs',False),
 '/dev/pts':('devpts',False),'/dev/shm':('tmpfs',False),'/dev/mqueue':('mqueue',False),
 '/sys':('sysfs',True),'/sys/fs/cgroup':('cgroup2',True)}
NETWORK_FILES=frozenset(('/etc/resolv.conf','/etc/hostname','/etc/hosts'))
READONLY_PROC=frozenset(('/proc/asound','/proc/bus','/proc/fs','/proc/irq','/proc/sys','/proc/sysrq-trigger'))
MASKED=frozenset(('/proc/acpi','/proc/interrupts','/proc/kcore','/proc/keys','/proc/latency_stats',
 '/proc/timer_list','/proc/timer_stats','/proc/sched_debug','/proc/scsi','/sys/firmware','/sys/devices/virtual/powercap'))

def unescape(value):
    value=re.sub(r'\\(040|011|012|134)',lambda m:chr(int(m[1],8)),value)
    if '\\' in value or any(ord(c)<32 for c in value):fail('MOUNTINFO_INVALID')
    return value

def effective_policy(raw,socket_dest='/var/run/postgresql',inspection=None,metadata=None):
    return mount_policy.evaluate(raw,socket_dest,inspection,metadata,sys.modules[__name__])

SNAPSHOT_FIELDS={'GENERATED_DNS':'ResolvConfPath','GENERATED_HOSTNAME':'HostnamePath','GENERATED_HOSTS':'HostsPath'}
SNAPSHOT_REASONS=frozenset(('SOURCE_PRE_CID_MISMATCH','SOURCE_POST_CID_MISMATCH','SOURCE_POST_INSPECT_INVALID',
 'SOURCE_POST_NOT_RUNNING','SOURCE_POST_FIELD_MISSING','SOURCE_POST_FIELD_NULL','SOURCE_POST_FIELD_EMPTY',
 'SOURCE_POST_FIELD_RELATIVE','SOURCE_POST_FIELD_TYPE'))
STAGES=STAGES|frozenset(('FIXTURE_INSPECT_RUNNING','FIXTURE_SOURCE_SNAPSHOT'))
REASONS=REASONS|SNAPSHOT_REASONS

def source_field_kind(inspection,field):
    if field not in inspection:return 'MISSING'
    value=inspection[field]
    if value is None:return 'NULL'
    if not isinstance(value,str):return 'UNSUPPORTED_TYPE'
    if not value:return 'EMPTY_STRING'
    return 'ABSOLUTE_STRING' if value.startswith('/') else 'RELATIVE_STRING'

def same_container(cid,inspection,reason):
    if not isinstance(inspection,dict) or inspection.get('Id',inspection.get('ID',''))!=cid:fail(reason)

def started_source_snapshot(cid,before):
    stage('FIXTURE_SOURCE_SNAPSHOT');same_container(cid,before,'SOURCE_PRE_CID_MISMATCH')
    raw=command(['docker','inspect',cid],'FIXTURE_INSPECT_RUNNING')
    stage('FIXTURE_SOURCE_SNAPSHOT')
    try:data=json.loads(raw)
    except (ValueError,TypeError):fail('SOURCE_POST_INSPECT_INVALID')
    if not isinstance(data,list) or len(data)!=1 or not isinstance(data[0],dict):fail('SOURCE_POST_INSPECT_INVALID')
    after=data[0];same_container(cid,after,'SOURCE_POST_CID_MISMATCH')
    if not isinstance(after.get('State'),dict) or after['State'].get('Running') is not True:fail('SOURCE_POST_NOT_RUNNING')
    post_policy=declared_policy(after)
    stage('FIXTURE_SOURCE_SNAPSHOT')
    kinds={label:{'before_start':source_field_kind(before,field),'after_start':source_field_kind(after,field)} for label,field in SNAPSHOT_FIELDS.items()}
    print('SOURCE_SNAPSHOT_EVIDENCE='+json.dumps({'same_container':True,'post_running':True,
      'post_declared_policy_verified':True,'field_kinds':kinds,'raw_values_retained':False},sort_keys=True))
    reject={'MISSING':'SOURCE_POST_FIELD_MISSING','NULL':'SOURCE_POST_FIELD_NULL','EMPTY_STRING':'SOURCE_POST_FIELD_EMPTY',
      'RELATIVE_STRING':'SOURCE_POST_FIELD_RELATIVE','UNSUPPORTED_TYPE':'SOURCE_POST_FIELD_TYPE'}
    for label in SNAPSHOT_FIELDS:
        if kinds[label]['after_start']!='ABSOLUTE_STRING':fail(reject[kinds[label]['after_start']])
    STATE['last_confirmed_stage']='FIXTURE_SOURCE_SNAPSHOT'
    return after,post_policy

def create_cluster(auth):
    if auth not in ('trust','scram-sha-256'):fail('UNKNOWN')
    argv=['docker','create','--platform=linux/amd64','--pull=never','--network=none','--ipc=private',
      '--read-only','--cgroupns=private','--cap-drop=ALL','--security-opt=no-new-privileges','--user=postgres','--workdir=/',
      '--pids-limit=64','--memory=512m','--label','synthetic-pg-probe=1']
    for dest,opts in TMPFS.items():argv+=['--tmpfs',dest+':'+opts]
    argv+=['--env','PGDATA='+probe.DATA,'--entrypoint','/bin/sleep',probe.IMAGE['image'],'600']
    cid=command(argv,'FIXTURE_CREATE').decode('ascii').strip()
    if not re.fullmatch('[0-9a-f]{64}',cid):fail('FIXTURE_CONTAINER_ID_INVALID')
    probe.OWNED.add(cid);stage('FIXTURE_LEDGER')
    ledger=Path(os.environ['PROBE_LEDGER'])
    if ledger.name!='owned-containers.txt' or ledger.parent.resolve()!=Path(os.environ['HOME']).resolve().parent:fail('OWNERSHIP_LEDGER_LOCATION_INVALID')
    with ledger.open('a',encoding='ascii') as handle:handle.write(cid+'\n')
    inspection=json.loads(command(['docker','inspect',cid],'FIXTURE_INSPECT'))[0]
    same_container(cid,inspection,'SOURCE_PRE_CID_MISMATCH')
    policy=declared_policy(inspection)
    command(['docker','start',cid],'FIXTURE_START',timeout=10)
    inspection,post_policy=started_source_snapshot(cid,inspection)
    policy.update(post_policy)
    capability=runtime_probe.capabilities(cid,command,fail)
    socket_dest=command(probe.owned_exec(cid,['readlink','-f','--',probe.SOCKET]),'FIXTURE_SOCKET_PATH').decode('ascii').strip()
    raw=command(probe.owned_exec(cid,['cat','/proc/self/mountinfo']),'FIXTURE_MOUNTINFO')
    rows=mount_policy.parse(raw,sys.modules[__name__])
    _,masks,_=mount_policy.allowed(rows,inspection,socket_dest,sys.modules[__name__])
    metadata=runtime_probe.metadata(cid,sorted(rows),masks,command,fail)
    policy.update(effective_policy(raw,socket_dest,inspection,metadata))
    print('RUNTIME_PREFLIGHT_EVIDENCE='+json.dumps(dict(capability,policy=policy),sort_keys=True))
    uid=command(probe.owned_exec(cid,['id','-u']),'FIXTURE_UID').strip()
    status=command(probe.owned_exec(cid,['cat','/proc/self/status']),'FIXTURE_PRIVILEGES')
    caps=re.search(rb'^CapEff:\s*([0-9a-fA-F]+)',status,re.M);privs=re.search(rb'^NoNewPrivs:\s*([01])',status,re.M)
    if not(uid.isdigit() and int(uid)>0 and caps and int(caps[1],16)==0 and privs and privs[1]==b'1'):fail('RUNTIME_PRIVILEGES_FAILED')
    policy['runtime_nonroot_and_zero_caps_confirmed']=True
    def shell(text,phase,timeout):return command(probe.owned_exec(cid,['/bin/sh','-ceu',text]),phase,timeout=timeout)
    shell('initdb -D "$PGDATA" --auth-local=trust --auth-host=reject >/tmp/init.log 2>&1','FIXTURE_INITDB',30)
    start='pg_ctl -D "$PGDATA" -l /tmp/server.log -t 20 -w -o "-c listen_addresses=\'\' -c unix_socket_directories=/var/run/postgresql" start >/tmp/start.log 2>&1'
    shell(start,'FIXTURE_SERVER_START',30)
    command(probe.owned_exec(cid,['psql','-X','-q','-w','-h',probe.SOCKET,'-p','5432','-U','postgres','-d','postgres','-v','ON_ERROR_STOP=1','-c','CREATE TABLE probe_state (marker integer, flag boolean);']),'FIXTURE_CREATE_TABLE')
    if auth!='trust':
        shell('pg_ctl -D "$PGDATA" -m fast -t 10 -w stop >/tmp/stop.log 2>&1','FIXTURE_AUTH_STOP',15)
        shell("printf 'local all all %s\\n' '"+auth+"' > \"$PGDATA/pg_hba.conf\"",'FIXTURE_AUTH_CONFIG',5)
        shell(start,'FIXTURE_AUTH_START',30)
    versions={}
    for program in ('postgres','psql'):
        raw=command(probe.owned_exec(cid,[program,'--version']),'FIXTURE_VERSION')
        if not re.search(rb'\b17\.9\b',raw):fail('LAB_VERSION_NOT_17_9')
        versions[program]='17.9'
    return cid,policy,versions
