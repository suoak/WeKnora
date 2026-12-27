"""Read-only image/CLI capability gate; never starts a database server."""
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tarfile

HERE=Path(__file__).resolve().parent
IMAGE=json.loads((HERE/'IMAGE.json').read_text(encoding='ascii'))
OWNED=set()
ENV=None

class PreflightFailure(Exception):
    pass

def verify_saved_config(archive,metadata):
    digest=metadata['config_digest'].split(':',1)[1]
    with tarfile.open(archive,'r') as tf:
        members=[m for m in tf.getmembers() if m.name in (digest+'.json','blobs/sha256/'+digest)]
        if len(members)!=1 or not members[0].isfile() or not 1<=members[0].size<=8*1024*1024:
            raise PreflightFailure('SAVED_CONFIG_OBJECT_MISSING')
        raw=tf.extractfile(members[0]).read()
    if 'sha256:'+hashlib.sha256(raw).hexdigest()!=metadata['config_digest']:
        raise PreflightFailure('SAVED_CONFIG_DIGEST_MISMATCH')
    config=json.loads(raw)
    if (config.get('os'),config.get('architecture'))!=('linux','amd64'):
        raise PreflightFailure('SAVED_CONFIG_PLATFORM_MISMATCH')
    paths=[s[5:] for s in config.get('config',{}).get('Env',[]) if s.startswith('PATH=')]
    if paths!=[metadata['path']]:
        raise PreflightFailure('SAVED_CONFIG_PATH_MISMATCH')
    if config.get('config',{}).get('User','')!=metadata['default_user'] or config.get('config',{}).get('WorkingDir','')!=metadata['default_workdir']:
        raise PreflightFailure('SAVED_CONFIG_DEFAULTS_MISMATCH')
    return metadata['config_digest']

def image_id_kind(inspected,metadata):
    manifest=metadata['image'].rsplit('@',1)[1]
    if not any(x.endswith('@'+manifest) for x in inspected.get('RepoDigests',[])):
        raise PreflightFailure('PULLED_MANIFEST_REFERENCE_MISMATCH')
    if inspected.get('Id')==metadata['config_digest']:
        return 'config_digest'
    if inspected.get('Id')==manifest:
        return 'manifest_digest'
    raise PreflightFailure('IMAGE_ID_SEMANTICS_UNKNOWN')

def check_argv(argv):
    if not isinstance(argv,(list,tuple)) or not argv or argv[0]!='docker':
        raise PreflightFailure('UNAPPROVED_PREFLIGHT_PROGRAM')
    if argv[1]=='image':
        if argv[2] not in ('inspect','save') or argv[-1]!=IMAGE['image']:
            raise PreflightFailure('UNAPPROVED_IMAGE_OPERATION')
    elif argv[1]=='create':
        required={'--network=none','--ipc=private','--read-only','--cap-drop=ALL',
                  '--security-opt=no-new-privileges','--pull=never',IMAGE['image']}
        if not required<=set(argv) or '--mount' in argv or '-v' in argv:
            raise PreflightFailure('UNAPPROVED_PREFLIGHT_CONTAINER')
    elif argv[1] in ('start','inspect','rm'):
        values=[x for x in argv[2:] if not x.startswith('-')]
        if not values or any(x not in OWNED for x in values):
            raise PreflightFailure('UNOWNED_PREFLIGHT_CONTAINER')
    else:
        raise PreflightFailure('UNAPPROVED_PREFLIGHT_OPERATION')

def audit(event,args):
    if event in ('socket.connect','socket.bind','socket.getaddrinfo','os.system'):
        raise PreflightFailure('PREFLIGHT_HOST_NETWORK_FORBIDDEN')
    if event=='subprocess.Popen':
        check_argv(args[1])

def run(argv,timeout=10):
    check_argv(argv)
    result=subprocess.run(argv,capture_output=True,timeout=timeout,env=ENV)
    if result.returncode or result.stderr:
        raise PreflightFailure('PREFLIGHT_CONTROL_FAILED')
    return result.stdout

SCRIPT=r'''set -eu
test -x /bin/sh
test -x /bin/sleep
/bin/sleep 0
printf 'path=%s\n' "$PATH"
for program in initdb pg_ctl psql postgres; do
  resolved="$(command -v "$program")"
  test -x "$resolved"
  printf 'tool_%s=%s\n' "$program" "$resolved"
done
printf 'psql_version=%s\n' "$(psql --version)"
printf 'postgres_version=%s\n' "$(postgres --version)"
if output="$(env -i PATH=/usr/local/bin:/usr/bin:/bin PGPASSFILE=/dev/null PGSERVICEFILE=/dev/null psql --version 2>&1)"; then
  restricted=0
else
  restricted=$?
fi
printf 'restricted_rc=%s\n' "$restricted"
if test "$restricted" = 0; then printf 'restricted_version=%s\n' "$output"; fi
test ! -e /synthetic-no-socket
if error="$(env -i PATH="$PATH" PGPASSFILE=/dev/null PGSERVICEFILE=/dev/null psql -X -q -w -h /synthetic-no-socket -p 5432 -U postgres -d postgres </dev/null 2>&1)"; then
  no_service=0
else
  no_service=$?
fi
printf 'no_service_rc=%s\n' "$no_service"
case "$error" in *WARNING:*) warning=1;; *) warning=0;; esac
case "$error" in *'psql: error:'*) client_format=1;; *) client_format=0;; esac
printf 'warning=%s\nclient_format=%s\n' "$warning" "$client_format"
'''

def parse_capabilities(raw):
    fields={}
    for line in raw.decode('ascii').splitlines():
        k,sep,value=line.partition('=')
        if not sep or k in fields:
            raise PreflightFailure('CAPABILITY_RESPONSE_INVALID')
        fields[k]=value
    keys={'path','tool_initdb','tool_pg_ctl','tool_psql','tool_postgres','psql_version','postgres_version',
          'restricted_rc','no_service_rc','warning','client_format'}
    if fields.get('restricted_rc')=='0':
        keys.add('restricted_version')
    if set(fields)!=keys:
        raise PreflightFailure('CAPABILITY_FIELD_SET_INVALID')
    if fields.get('path')!=IMAGE['path'] or fields.get('no_service_rc')!='2' or fields.get('client_format')!='1':
        raise PreflightFailure('CAPABILITY_REFERENCE_FAILED')
    for name in ('psql_version','postgres_version'):
        if not re.search(r'(?:^|[\s)])17\.9(?:\s|$)',fields.get(name,'')):
            raise PreflightFailure('CAPABILITY_VERSION_MISMATCH')
    for program in ('initdb','pg_ctl','psql','postgres'):
        if not re.fullmatch(r'/[A-Za-z0-9_./+-]+',fields.get('tool_'+program,'')):
            raise PreflightFailure('CAPABILITY_TOOL_PATH_INVALID')
    if fields.get('restricted_rc') not in ('0','127') or fields.get('warning') not in ('0','1'):
        raise PreflightFailure('CAPABILITY_PROFILE_UNSUPPORTED')
    if fields['restricted_rc']=='0' and not re.search(r'(?:^|[\s)])17\.9(?:\s|$)',fields.get('restricted_version','')):
        raise PreflightFailure('RESTRICTED_CLIENT_VERSION_MISMATCH')
    return {'path':fields['path'],'restricted_available':fields['restricted_rc']=='0',
            'warning_present':fields['warning']=='1','psql_version':'17.9','postgres_version':'17.9',
            'sleep_absolute_confirmed':True,'tools_executable_confirmed':True}

def capability_container(user,ledger):
    cid=run(['docker','create','--platform=linux/amd64','--pull=never','--network=none',
             '--ipc=private','--read-only','--cap-drop=ALL','--security-opt=no-new-privileges',
             '--user='+user,'--workdir=/','--pids-limit=32','--memory=128m',
             '--label','synthetic-pg-probe=1',
             '--tmpfs','/tmp:rw,nosuid,nodev,mode=1777,size=16m',
             '--tmpfs','/var/lib/postgresql/data:rw,nosuid,nodev,mode=1777,size=1m',
             '--entrypoint','/bin/sh',IMAGE['image'],'-ceu',SCRIPT]).decode('ascii').strip()
    if not re.fullmatch(r'[0-9a-f]{64}',cid):
        raise PreflightFailure('CAPABILITY_CONTAINER_ID_INVALID')
    OWNED.add(cid)
    with ledger.open('a',encoding='ascii') as handle:
        handle.write(cid+'\n')
    try:
        c=json.loads(run(['docker','inspect',cid]))[0]
        h=c['HostConfig']
        if not (h['NetworkMode']=='none' and h['ReadonlyRootfs'] and not h['Privileged']
                and h['PidMode']=='' and h['IpcMode']=='private' and not h.get('CapAdd')
                and 'ALL' in [v.upper() for v in h['CapDrop']]
                and any(v.startswith('no-new-privileges') for v in h['SecurityOpt'])
                and h['PidsLimit']==32 and h['Memory']==134217728 and h['PortBindings'] in ({},None)
                and c['Config']['User']==user and all(m['Type']=='tmpfs' for m in c['Mounts'])):
            raise PreflightFailure('CAPABILITY_ISOLATION_FAILED')
        return parse_capabilities(run(['docker','start','--attach',cid],timeout=25))
    finally:
        run(['docker','rm','-f',cid])
        OWNED.remove(cid)

def main(output):
    global ENV
    if sys.platform!='linux' or os.geteuid()==0:
        raise PreflightFailure('NONROOT_LINUX_REQUIRED')
    allowed={'PATH','HOME','DOCKER_CONFIG','TMPDIR','PYTHONDONTWRITEBYTECODE','LC_CTYPE','PROBE_LEDGER'}
    if set(os.environ)-allowed:
        raise PreflightFailure('UNCLEAN_PREFLIGHT_ENV')
    ENV=dict(os.environ)
    output=Path(output)
    parent=Path(os.environ['HOME']).resolve().parent
    ledger=Path(os.environ['PROBE_LEDGER'])
    if output.name!='preflight.json' or output.parent.resolve()!=parent or ledger.parent.resolve()!=parent:
        raise PreflightFailure('PREFLIGHT_OUTPUT_LOCATION_INVALID')
    if output.exists():
        raise PreflightFailure('PREFLIGHT_ALREADY_EXISTS')
    sys.addaudithook(audit)
    archive=parent/'image-save.tar'
    if archive.exists():
        raise PreflightFailure('PREFLIGHT_ARCHIVE_ALREADY_EXISTS')
    inspected=json.loads(run(['docker','image','inspect',IMAGE['image']]))[0]
    kind=image_id_kind(inspected,IMAGE)
    run(['docker','image','save','--output',str(archive),IMAGE['image']],timeout=90)
    try:
        if not 1<=archive.stat().st_size<=2*1024**3:
            raise PreflightFailure('IMAGE_ARCHIVE_LIMIT')
        config_digest=verify_saved_config(archive,IMAGE)
    finally:
        archive.unlink()
    a=capability_container('root',ledger)
    b=capability_container('postgres',ledger)
    if a!=b:
        raise PreflightFailure('USER_CAPABILITY_PROFILES_DIFFER')
    profile=('restricted_present' if a['restricted_available'] else 'restricted_absent')+('_warning_present' if a['warning_present'] else '_warning_absent')
    result=dict(a,passed=True,image=IMAGE['image'],saved_config_digest=config_digest,
                image_id_semantics=kind,runtime_image_id=inspected['Id'],profile=profile,no_database_started=True)
    with output.open('x',encoding='ascii') as handle:
        json.dump(result,handle,sort_keys=True)
        handle.write('\n')
    output.chmod(0o444)
    print('IMAGE_PREFLIGHT_EVIDENCE='+json.dumps(result,sort_keys=True))

if __name__=='__main__':
    try:
        main(sys.argv[1])
    except Exception:
        print('IMAGE_PREFLIGHT_FAILED',file=sys.stderr)
        raise SystemExit(1)
