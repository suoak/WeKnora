"""Synthetic, disposable Docker PostgreSQL startup experiment; no existing DB."""
import errno
import hashlib
import json
import os
from pathlib import Path
import re
import socket
import subprocess
import sys
import tempfile
import time
from unittest.mock import patch
import client_legacy
import client_diagnostic
from contracts import CASES, Registry, ContractFailure, PROFILES

HERE = Path(__file__).resolve().parent
IMAGE = json.loads((HERE/'IMAGE.json').read_text(encoding='ascii'))
OWNED = set()
HOST_ENV = None
RUNTIME_IMAGE_ID = None
SOCKET = '/var/run/postgresql'
DATA = '/var/lib/postgresql/data/lab'
FRAMED = "SELECT COALESCE(json_agg(x), '[]'::json) FROM (SELECT marker, flag FROM probe_state) x;"
RAW_EMPTY = 'SELECT json_agg(x) FROM (SELECT marker, flag FROM probe_state) x;'
BAD_COLUMN = 'SELECT missing_marker FROM probe_state;'
MIXED = "DO $$ BEGIN RAISE WARNING 'synthetic'; RAISE EXCEPTION USING ERRCODE='42501', MESSAGE='synthetic'; END $$;"

class ProbeFailure(Exception):
    def __init__(self,code):
        self.code=code if isinstance(code,str) and re.fullmatch(r'[A-Z0-9_]{1,64}',code) else 'HARNESS_FAILED'
        super().__init__(self.code)

def validate_docker(argv):
    if not isinstance(argv,(list,tuple)) or len(argv)<2 or argv[0]!='docker':
        raise ProbeFailure('UNAPPROVED_PROCESS')
    op = argv[1]
    if op == 'create':
        required = {'--pull=never','--network=none','--ipc=private','--read-only','--cap-drop=ALL',
                    '--security-opt=no-new-privileges','--user=postgres','--pids-limit=64',
                    '--memory=512m',IMAGE['image']}
        if not required <= set(argv) or '--mount' in argv or '--volume' in argv or '-v' in argv:
            raise ProbeFailure('UNAPPROVED_CONTAINER_CREATE')
    elif op == 'exec':
        i = 2
        while i < len(argv) and argv[i].startswith('-'):
            if argv[i] in ('--user','--workdir'):
                i += 2
            elif argv[i] == '-i':
                i += 1
            else:
                raise ProbeFailure('UNAPPROVED_EXEC_OPTION')
        if i >= len(argv) or argv[i] not in OWNED:
            raise ProbeFailure('EXISTING_CONTAINER_ACCESS_FORBIDDEN')
    elif op in ('inspect','rm','start'):
        targets = [a for a in argv[2:] if not a.startswith('-')]
        if not targets or any(a not in OWNED for a in targets):
            raise ProbeFailure('UNOWNED_CONTAINER_ACCESS_FORBIDDEN')
    else:
        raise ProbeFailure('UNAPPROVED_DOCKER_OPERATION')

def audit(event, args):
    if event in ('socket.connect','socket.getaddrinfo','socket.bind','os.system'):
        raise ProbeFailure('HOST_NETWORK_OR_SHELL_FORBIDDEN')
    if event == 'subprocess.Popen':
        validate_docker(args[1])

def command(argv, timeout=5, step='DOCKER_CONTROL_FAILED'):
    validate_docker(argv)
    try:
        result = subprocess.run(argv, capture_output=True, timeout=timeout, env=HOST_ENV)
    except subprocess.TimeoutExpired:
        raise ProbeFailure(step+'_TIMEOUT') from None
    if result.returncode != 0:
        # Raw output is intentionally not published, including Docker errors.
        raise ProbeFailure(step)
    return result.stdout

def owned_exec(cid, args, user=None, cwd=None):
    result = ['docker','exec']
    if user is not None:
        result += ['--user',user]
    if cwd is not None:
        result += ['--workdir',cwd]
    return result + [cid] + list(args)

def inspect_policy(cid):
    c = json.loads(command(['docker','inspect',cid]))[0]
    h, mounts = c['HostConfig'], c['Mounts']
    ids={IMAGE['config_digest'],IMAGE['image'].rsplit('@',1)[1]}
    if not (RUNTIME_IMAGE_ID in ids and c['Image'] in ids and h['NetworkMode']=='none' and h['ReadonlyRootfs'] and not h['Privileged']
            and h['PidsLimit']==64 and h['Memory']==536870912
            and c['Config']['User']=='postgres' and not h.get('CapAdd')
            and 'ALL' in [v.upper() for v in h['CapDrop']]
            and any(v.startswith('no-new-privileges') for v in h['SecurityOpt'])
            and h['PortBindings'] in ({},None) and h['PidMode']=='' and h['IpcMode']=='private'
            and set(h['Tmpfs'])=={'/tmp',SOCKET,'/var/lib/postgresql/data'}
            and all(m['Type']=='tmpfs' for m in mounts)):
        raise ProbeFailure('FIXTURE_CONTAINER_POLICY_FAILED')
    return {'network':'none','root_read_only':True,'data_memory_only':True,
            'host_binds':0,'host_ports':0,'server_user_nonroot':True,
            'pids_limit':64,'memory_bytes':536870912,
            'container_image_id_semantics':'config_digest' if c['Image']==IMAGE['config_digest'] else 'manifest_digest'}

def create_cluster(auth):
    if auth not in ('trust','peer','scram-sha-256'):
        raise ProbeFailure('INVALID_AUTH_FIXTURE')
    cid = command(['docker','create','--platform=linux/amd64','--pull=never',
                   '--network=none','--ipc=private','--read-only','--cap-drop=ALL',
                   '--security-opt=no-new-privileges','--user=postgres',
                   '--workdir=/','--pids-limit=64','--memory=512m',
                   '--label','synthetic-pg-probe=1',
                   '--tmpfs','/tmp:rw,exec,nosuid,nodev,mode=1777,size=64m',
                   '--tmpfs',SOCKET+':rw,nosuid,nodev,mode=1777,size=16m',
                   '--tmpfs','/var/lib/postgresql/data:rw,nosuid,nodev,mode=1777,size=256m',
                   '--env','PGDATA='+DATA,'--entrypoint','/bin/sleep',
                   IMAGE['image'],'600'],step='FIXTURE_CREATE_FAILED').decode('ascii').strip()
    if not re.fullmatch(r'[0-9a-f]{64}',cid):
        raise ProbeFailure('CONTAINER_ID_INVALID')
    OWNED.add(cid)
    ledger=Path(os.environ['PROBE_LEDGER'])
    if ledger.name!='owned-containers.txt' or ledger.parent.resolve()!=Path(os.environ['HOME']).resolve().parent:
        raise ProbeFailure('OWNERSHIP_LEDGER_LOCATION_INVALID')
    with ledger.open('a',encoding='ascii') as handle:
        handle.write(cid+'\n')
    policy = inspect_policy(cid)
    # start is intentionally a separate, ownership-checked operation.
    start = subprocess.run(['docker','start',cid],capture_output=True,env=HOST_ENV,timeout=10)
    if start.returncode != 0:
        raise ProbeFailure('FIXTURE_START_FAILED')
    uid=command(owned_exec(cid,['id','-u'])).strip()
    status=command(owned_exec(cid,['cat','/proc/self/status']))
    caps=re.search(rb'^CapEff:\s*([0-9a-fA-F]+)',status,re.M)
    privs=re.search(rb'^NoNewPrivs:\s*([01])',status,re.M)
    if not (uid.isdigit() and int(uid)>0 and caps and int(caps[1],16)==0 and privs and privs[1]==b'1'):
        raise ProbeFailure('RUNTIME_FIXTURE_PRIVILEGES_FAILED')
    policy['runtime_nonroot_and_zero_caps_confirmed']=True
    setup = """set -eu
      initdb -D "$PGDATA" --auth-local=trust --auth-host=reject >/tmp/init.log 2>&1
      pg_ctl -D "$PGDATA" -l /tmp/server.log -t 20 -w -o "-c listen_addresses='' -c unix_socket_directories=/var/run/postgresql" start >/tmp/start.log 2>&1
      psql -X -q -w -h /var/run/postgresql -p 5432 -U postgres -d postgres -v ON_ERROR_STOP=1 -c 'CREATE TABLE probe_state (marker integer, flag boolean);'
    """
    command(owned_exec(cid,['/bin/sh','-ceu',setup]),timeout=45,step='FIXTURE_INITIALIZATION_FAILED')
    if auth != 'trust':
        # Only this new synthetic cluster is stopped/reconfigured/restarted.
        cfg = """set -eu
          pg_ctl -D "$PGDATA" -m fast -t 10 -w stop >/tmp/stop.log 2>&1
          printf 'local all all %s\n' '"""+auth+"""' > "$PGDATA/pg_hba.conf"
          pg_ctl -D "$PGDATA" -l /tmp/server.log -t 20 -w -o "-c listen_addresses='' -c unix_socket_directories=/var/run/postgresql" start >/tmp/restart.log 2>&1
        """
        command(owned_exec(cid,['/bin/sh','-ceu',cfg]),timeout=40,step='FIXTURE_AUTH_RESTART_FAILED')
    versions = {}
    for program in ('postgres','psql'):
        raw = command(owned_exec(cid,[program,'--version']))
        match = re.search(rb'\b17\.9\b',raw)
        if not match:
            raise ProbeFailure('LAB_VERSION_NOT_17_9')
        versions[program]='17.9'
    return cid, policy, versions

def client_argv(cid, spec):
    if spec['env'] not in ('inherited','clean_restricted','clean_image_path','missing_path'):
        raise ProbeFailure('INVALID_CLIENT_ENV')
    args=['psql','-X','-q','-w','-h',SOCKET,'-p','5432','-U','postgres','-d','postgres',
          '-A','-t','-v','ON_ERROR_STOP=1']
    if spec.get('stdin_file'):
        args += ['-f','-']
    if spec['env']!='inherited':
        path = {'clean_restricted':'/usr/local/bin:/usr/bin:/bin',
                'clean_image_path':IMAGE['path'],'missing_path':'/synthetic-no-programs'}[spec['env']]
        args=['env','-i','PATH='+path,'PGPASSFILE=/dev/null','PGSERVICEFILE=/dev/null']+args
    argv=['docker','exec','-i']
    if spec['user'] is not None:
        argv += ['--user',spec['user']]
    if spec['cwd'] is not None:
        argv += ['--workdir',spec['cwd']]
    return argv+[cid]+args

def probe(cid, module, spec, sql=FRAMED):
    module.SCHEMA_SQL = sql  # All variants are empty synthetic-table statements.
    session = module.PsqlSession()
    end = time.monotonic()+3
    process = None
    first_confirmed = False
    diagnostic = None
    observation = {'stdin_prefix_seen':False,'mixed_same_chunk_seen':False}
    wire={'phase':'UNKNOWN','last':'UNKNOWN','count':0}
    status,reason='stopped','UNKNOWN'
    rc='UNKNOWN'
    original_exchange=session.exchange
    def tracked_exchange(sql,end):
        value=original_exchange(sql,end)
        wire['last']=wire['phase']
        wire['count']+=1
        return value
    original_read=os.read
    def observed_read(fd,count):
        raw=original_read(fd,count)
        if process is not None and fd==process.stderr.fileno() and raw:
            observation['stdin_prefix_seen'] |= bool(re.search(rb'^psql:<stdin>:[0-9]+:',raw,re.M))
            observation['mixed_same_chunk_seen'] |= bool(re.search(rb'(?:WARNING|NOTICE):',raw) and re.search(rb'(?:ERROR|FATAL|PANIC):',raw))
        return raw
    try:
        wire['phase']='CLIENT_START'
        if hasattr(session,'set_diagnostic_phase'):
            session.set_diagnostic_phase('CLIENT_START')
        argv=client_argv(cid,spec)
        validate_docker(argv)
        process=subprocess.Popen(argv,stdin=subprocess.PIPE,stdout=subprocess.PIPE,stderr=subprocess.PIPE,bufsize=0,env=HOST_ENV)
        session.process=process
        if hasattr(session,'set_diagnostic_phase'):
            session.client_started=True
            session.set_diagnostic_phase('CLIENT_STARTED')
        with patch.object(module.os,'read',side_effect=observed_read),patch.object(session,'exchange',side_effect=tracked_exchange):
            wire['phase']='SCHEMA_BEGIN'
            session.execute(module.BEGIN,end)
            first_confirmed=True
            for phase,sql_set in zip(('SCHEMA_SET_STATEMENT_TIMEOUT','SCHEMA_SET_LOCK_TIMEOUT'),module.SETS):
                wire['phase']=phase
                session.execute(sql_set,end)
            wire['phase']='SCHEMA_SELECT'
            rows=session.query(sql,end)
            if sql==FRAMED and rows!=[]:
                raise ProbeFailure('SYNTHETIC_EMPTY_RESULT_INVALID')
            if hasattr(session,'mark_schema_validated'):
                session.mark_schema_validated()
            wire['phase']='SCHEMA_COMMIT'
            session.execute('COMMIT;',end)
            wire['phase']='CLIENT_FINISH'
            session.finish(end)
            wire['phase']='COMPLETE'
        status,reason='observed','NONE'
    except ProbeFailure:
        raise
    except module.Stop as error:
        reason=error.code
    except json.JSONDecodeError:
        if sql!=RAW_EMPTY or wire['phase']!='SCHEMA_SELECT' or wire['count']!=4:
            raise ProbeFailure('UNEXPECTED_JSON_FAILURE') from None
        reason='EMPTY_AGGREGATE_NOT_JSON'
    except BrokenPipeError:
        if process is None or wire['phase']!='SCHEMA_BEGIN' or wire['count']!=0:
            raise ProbeFailure('UNEXPECTED_PIPE_CLOSURE') from None
        try:
            exit_code=process.wait(timeout=.5)
        except Exception:
            raise ProbeFailure('PIPE_EXIT_UNCONFIRMED') from None
        if type(exit_code) is not int or exit_code==0:
            raise ProbeFailure('PIPE_EXIT_UNEXPECTED')
        reason='CLIENT_PIPE_CLOSED'
    except Exception:
        raise ProbeFailure('HARNESS_UNEXPECTED_EXCEPTION') from None
    finally:
        cleanup_failed=False
        try:
            if hasattr(session,'diagnostic_snapshot'):
                diagnostic=session.diagnostic_snapshot()
                rc=diagnostic['client_exit_code_before_cleanup']
            elif process is not None:
                value=process.poll()
                rc=value if type(value) is int else 'UNKNOWN'
        except Exception:
            cleanup_failed=True
        try:
            session.close(status=='observed')
        except Exception:
            cleanup_failed=True
        if process is not None:
            try:
                process.wait(timeout=.5)
            except subprocess.TimeoutExpired:
                try:
                    process.kill()
                    process.wait(timeout=.5)
                except Exception:
                    cleanup_failed=True
            except Exception:
                cleanup_failed=True
        if cleanup_failed:
            raise ProbeFailure('CLIENT_CLEANUP_OR_SNAPSHOT_FAILED')
    return dict(execution_state='EXECUTED',skipped=False,framework_error=False,
                status=status,reason=reason,first_begin_echo_confirmed=first_confirmed,
                phase=wire['phase'],echo_confirmed_count=wire['count'],last_echo_confirmed_phase=wire['last'],
                client_exit_code_before_cleanup=rc,diagnostics=diagnostic,**observation)

def main():
    global HOST_ENV,RUNTIME_IMAGE_ID
    if sys.platform!='linux' or os.geteuid()==0:
        raise ProbeFailure('NONROOT_HOSTED_LINUX_REQUIRED')
    allowed={'PATH','HOME','DOCKER_CONFIG','TMPDIR','PYTHONDONTWRITEBYTECODE','LC_CTYPE','PROBE_LEDGER','PROBE_PREFLIGHT'}
    if set(os.environ)-allowed:
        raise ProbeFailure('HOST_TEST_ENV_NOT_CLEAN')
    HOST_ENV=dict(os.environ)
    preflight_path=Path(os.environ['PROBE_PREFLIGHT'])
    if preflight_path.parent.resolve()!=Path(os.environ['HOME']).resolve().parent or preflight_path.name!='preflight.json':
        raise ProbeFailure('PREFLIGHT_LOCATION_INVALID')
    preflight=json.loads(preflight_path.read_text(encoding='ascii'))
    if not (preflight.get('passed') is True and preflight.get('image')==IMAGE['image']
            and preflight.get('saved_config_digest')==IMAGE['config_digest']
            and preflight.get('path')==IMAGE['path'] and preflight.get('profile') in PROFILES
            and preflight.get('psql_version')=='17.9' and preflight.get('postgres_version')=='17.9'
            and preflight.get('no_database_started') is True
            and preflight.get('sleep_absolute_confirmed') is True and preflight.get('tools_executable_confirmed') is True
            and type(preflight.get('restricted_available')) is bool and type(preflight.get('warning_present')) is bool):
        raise ProbeFailure('PREFLIGHT_EVIDENCE_INVALID')
    selected=('restricted_present' if preflight['restricted_available'] else 'restricted_absent')+('_warning_present' if preflight['warning_present'] else '_warning_absent')
    if preflight['profile']!=selected:
        raise ProbeFailure('PREFLIGHT_CONTRACT_PROFILE_MISMATCH')
    ids={'config_digest':IMAGE['config_digest'],'manifest_digest':IMAGE['image'].rsplit('@',1)[1]}
    if preflight.get('runtime_image_id')!=ids.get(preflight.get('image_id_semantics')):
        raise ProbeFailure('PREFLIGHT_IMAGE_ID_SEMANTICS_INVALID')
    RUNTIME_IMAGE_ID=preflight['runtime_image_id']
    registry=Registry(preflight['profile'])
    print('CONTRACTS_LOCKED='+json.dumps({'profile':preflight['profile'],'count':64,
          'sha256':hashlib.sha256((HERE/'EXPECTATIONS.json').read_bytes()).hexdigest()},sort_keys=True))
    sys.addaudithook(audit)
    evidence={'image':IMAGE['image'],'clusters':[],'cases':[],'no_existing_database':True,
              'production_reproduction_claimed':False,'raw_errors_logged':False,
              'suite_status':'FAILED','framework_failure':None,'framework_stage':'FIXTURE_SETUP',
              'current_case':None,'expected_cases':64,'profile':preflight['profile']}
    try:
        for auth in ('trust','peer','scram-sha-256'):
            evidence['framework_stage']='FIXTURE_SETUP'
            cid,policy,versions=create_cluster(auth)
            evidence['clusters'].append({'auth':auth,'policy':policy,'versions':versions})
            for label,module in (('legacy',client_legacy),('diagnostic',client_diagnostic)):
                for contract in registry.expected.values():
                    if contract['auth']!=auth or contract['adapter']!=label:
                        continue
                    spec=contract['spec']
                    evidence['current_case']=contract['key']
                    evidence['framework_stage']='CASE_EXECUTION'
                    sql={'raw_empty_aggregate':RAW_EMPTY,'stdin_error_format':BAD_COLUMN,
                         'mixed_message_format':MIXED}.get(spec['name'],FRAMED)
                    result=probe(cid,module,spec,sql)
                    evidence['framework_stage']='CASE_VALIDATION'
                    registry.accept(contract['key'],result)
                    evidence['cases'].append(dict(key=contract['key'],**result))
            evidence['framework_stage']='FIXTURE_STATUS'
            command(owned_exec(cid,['pg_ctl','-D',DATA,'status']))
            evidence['framework_stage']='FIXTURE_CLEANUP'
            command(['docker','rm','-f',cid])
            OWNED.remove(cid)
        evidence['framework_stage']='SUITE_VALIDATION'
        registry.finish()
        evidence['suite_status']='PASSED'
        evidence['framework_stage']=None
        evidence['current_case']=None
    except (ProbeFailure,ContractFailure) as error:
        evidence['framework_failure']='HARNESS_FAILED' if isinstance(error,ProbeFailure) else 'CASE_CONTRACT_FAILED'
        raise
    except Exception:
        evidence['framework_failure']='HARNESS_UNEXPECTED_EXCEPTION'
        raise ProbeFailure('HARNESS_UNEXPECTED_EXCEPTION') from None
    finally:
        for cid in list(OWNED):
            try:
                command(['docker','rm','-f',cid])
                OWNED.remove(cid)
            except Exception:
                evidence['cleanup_failed']=True
                evidence['suite_status']='FAILED'
                evidence['framework_failure']='CLEANUP_FAILED'
                evidence['framework_stage']='FORCED_CLEANUP'
        evidence['remaining_owned_containers']=len(OWNED)
        print('SYNTHETIC_PG_EVIDENCE='+json.dumps(evidence,sort_keys=True))
    if OWNED:
        raise ProbeFailure('FIXTURE_CLEANUP_FAILED')

if __name__=='__main__':
    try:
        main()
    except Exception as error:
        # Closed class names only; never exception text or raw subprocess logs.
        print('SYNTHETIC_PG_FAILED='+type(error).__name__,file=sys.stderr)
        raise SystemExit(1)
