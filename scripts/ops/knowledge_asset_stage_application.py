"""Build source-pinned test application images without changing live services.

Consumes a completed owned application test/build and a locally built frontend.
Never starts a Worker, changes database state, or touches another service.
"""
import argparse
import hashlib
import json
from pathlib import Path
import subprocess
import tarfile

import upstream_v091_test_host as host


WORKER = r'''
import datetime,hashlib,json,os,pathlib,socket,subprocess
assert socket.gethostname()=='aqyfzx10' and os.geteuid()==1000
root=pathlib.Path(ROOT)
assert root.resolve()==root and root.stat().st_uid==os.geteuid()
result={'source_sha':SHA,'status':'RUNNING','scope':'image staging only; no application deployment or E2E',
 'started_utc':datetime.datetime.now(datetime.timezone.utc).isoformat(),'images':{}}
def save():
 p=root/'result.next.json';p.write_text(json.dumps(result,indent=2));p.replace(root/'result.json')
def run(args,timeout=60):
 p=subprocess.run(args,capture_output=True,timeout=timeout)
 if p.returncode:raise RuntimeError('staging command failed: '+args[1])
 return p.stdout
save()
try:
 ns={'__name__':'stage_admission'};exec(GUARD,ns)
 lease=ns['acquire_execution_lease'](PARENT)
 result['admission']=ns['require_admission']('start',4*1024**3,4*1024**3)
 tested=pathlib.Path(TESTED)
 receipt=json.loads((tested/'result.json').read_text())
 assert receipt['source_sha']==SHA and receipt['status']=='PASS' and receipt.get('finished_utc')
 assert receipt['test_exit_code']==0 and receipt['application_build_exit_code']==0
 for name in receipt['created_containers']:
  info=json.loads(run(['docker','inspect',name]))[0]
  assert info['Config']['Labels'].get('knowhub.asset-retention-test')==SHA and not info['State']['Running']
 source=tested/'source';binary=tested/'application-build/WeKnora'
 assert hashlib.sha256(binary.read_bytes()).hexdigest()==receipt['application_binary_sha256']
 assert hashlib.sha256((root/'frontend.tar').read_bytes()).hexdigest()==FRONTEND_HASH
 import tarfile,shutil
 frontend=root/'frontend';frontend.mkdir()
 with tarfile.open(root/'frontend.tar') as archive:
  for member in archive.getmembers():
   assert member.isfile() or member.isdir()
   assert not member.name.startswith('/') and '..' not in pathlib.PurePosixPath(member.name).parts
   target=frontend/member.name
   if member.isdir():target.mkdir(parents=True,exist_ok=True)
   else:
    target.parent.mkdir(parents=True,exist_ok=True)
    with archive.extractfile(member) as incoming,target.open('xb') as outgoing:shutil.copyfileobj(incoming,outgoing)
 old_names={'app':'knowhub-feishu-single-app-20261211',
 'frontend':'knowhub-feishu-v2-d6e99d894d3a-frontend-1',
 'docreader':'knowhub-feishu-v2-d6e99d894d3a-docreader-1'}
 for component,name in old_names.items():
  result['phase']=component;save()
  info=json.loads(run(['docker','inspect',name]))[0]
  base=info['Image']
  assert base.startswith('sha256:')
  # BuildKit interprets a bare image ID in FROM as a remote repository.
  # Give this already verified local image an owned tag, with no pull.
  base_tag='knowhub-asset-base-'+component+':'+base.split(':')[1]
  run(['docker','image','tag',base,base_tag])
  assert json.loads(run(['docker','image','inspect',base_tag]))[0]['Id']==base
  context=root/('image-'+component);context.mkdir()
  if component=='app':
   shutil.copy2(binary,context/'WeKnora')
   for directory in ['config','scripts','migrations']:
    shutil.copytree(source/directory,context/directory)
   for shell in (context/'scripts').rglob('*.sh'):
    shell.write_bytes(shell.read_bytes().replace(b'\r\n',b'\n'))
   body='COPY WeKnora /app/WeKnora\nCOPY migrations /app/migrations\nCOPY scripts /app/scripts\nCOPY config /app/config\nRUN chmod +x /app/WeKnora /app/scripts/*.sh\n'
  elif component=='frontend':
   shutil.copytree(frontend,context/'dist')
   for f in ['nginx.conf','nginx-api-proxy.conf','nginx-http.conf','docker-entrypoint.sh']:
    shutil.copy2(source/'frontend'/f,context/f)
   shell=context/'docker-entrypoint.sh';shell.write_bytes(shell.read_bytes().replace(b'\r\n',b'\n'))
   body='COPY dist /usr/share/nginx/html\nCOPY nginx.conf /etc/nginx/templates/default.conf.template\nCOPY nginx-api-proxy.conf /etc/nginx/api-proxy.conf\nCOPY nginx-http.conf /etc/nginx/conf.d/00-weknora-http.conf\nCOPY docker-entrypoint.sh /docker-entrypoint.sh\nRUN chmod +x /docker-entrypoint.sh\n'
  else:
   for name in ['uv.lock','pyproject.toml']:
    current=(source/'docreader'/name).read_bytes()
    installed_file=context/('installed-'+name)
    run(['docker','cp',old_names['docreader']+':/app/'+name,str(installed_file)])
    installed=installed_file.read_bytes()
    assert current.replace(b'\r\n',b'\n')==installed.replace(b'\r\n',b'\n'),'DocReader dependency lock differs; full dependency rebuild required'
    shutil.copy2(source/'docreader'/name,context/name)
   result['docreader_dependency_identity']='LF-normalized lock and project files match the installed pinned runtime'
   shutil.copytree(source/'docreader',context/'docreader')
   for shell in (context/'docreader').rglob('*.sh'):
    shell.write_bytes(shell.read_bytes().replace(b'\r\n',b'\n'))
   body='COPY pyproject.toml uv.lock /app/\nCOPY docreader /app/docreader\nRUN bash /app/docreader/scripts/generate_proto.sh\n'
  (context/'Dockerfile').write_text('FROM '+base_tag+'\nLABEL org.opencontainers.image.revision="'+SHA+'"\n'+body)
  tag='knowhub-asset-p0-'+component+':'+SHA
  with (root/(component+'-build.log')).open('xb') as log:
   p=subprocess.run(['docker','build','--pull=false','--network','none','--memory','4g','--label',
    'knowhub.asset-stage='+SHA,'-t',tag,str(context)],stdout=log,stderr=subprocess.STDOUT,timeout=1200)
  assert p.returncode==0,component+' image build failed'
  built=json.loads(run(['docker','image','inspect',tag]))[0]
  assert built['Config']['Labels']['org.opencontainers.image.revision']==SHA
  result['images'][component]={'id':built['Id'],'tag':tag,'base_image':base};save()
 result['status']='PASS'
except Exception as error:
 result['status']='FAIL';result['error_type']=type(error).__name__
 if isinstance(error,AssertionError):result['reason']=str(error)
finally:
 result['finished_utc']=datetime.datetime.now(datetime.timezone.utc).isoformat();save()
'''


def target(sha, attempt):
    if len(sha) != 40 or any(c not in '0123456789abcdef' for c in sha) or not attempt.isdecimal() or not 1 <= int(attempt) <= 999:
        raise ValueError('exact source SHA and bounded numeric attempt required')
    return host.PARENT + '/asset-unified-' + sha[:12] + ('' if attempt == '1' else '-attempt-' + attempt)


def start(sha, attempt, stage_attempt='1'):
    if len(sha) != 40 or any(c not in '0123456789abcdef' for c in sha) or not attempt.isdecimal():
        raise ValueError('exact source SHA and numeric test attempt required')
    dist = host.ROOT / 'frontend/dist'
    if not (dist / 'index.html').is_file():
        raise ValueError('build the source-pinned frontend first')
    # The existing Vite footer deliberately embeds seven characters. Pin the
    # full checkout and clean source as well; OCI metadata carries all 40.
    if not any(sha[:7].encode() in file.read_bytes() for file in dist.rglob('*.js')):
        raise ValueError('frontend build does not contain the selected source version')
    if subprocess.check_output(['git', 'rev-parse', 'HEAD'], cwd=host.ROOT, text=True).strip() != sha:
        raise ValueError('frontend checkout must match the selected source')
    subprocess.run(['git', 'diff', '--quiet', 'HEAD', '--', 'frontend'], cwd=host.ROOT, check=True)
    archive = host.ROOT / 'docs/development/knowledge-asset-protection/evidence/local/frontend-stage.tar'
    with tarfile.open(archive, 'w') as package:
        for file in sorted(dist.rglob('*')):
            if file.is_file():
                package.add(file, arcname=file.relative_to(dist), recursive=False)
    remote = target(sha, stage_attempt)
    worker = ('ROOT=' + repr(remote) + '\nPARENT=' + repr(host.PARENT) + '\nSHA=' + repr(sha) +
              '\nTESTED=' + repr(host.PARENT + '/asset-application-' + sha[:12] + '-attempt-' + attempt) +
              '\nGUARD=' + repr(host.resource_guard_source()) + '\nFRONTEND_HASH=' +
              repr(hashlib.sha256(archive.read_bytes()).hexdigest()) + '\n' + WORKER)
    with host.connect() as client:
        host.execute(client, f"import pathlib,os\np=pathlib.Path({remote!r})\n"
                     f"assert p.parent.resolve()==pathlib.Path({host.PARENT!r})\n"
                     "assert p.parent.stat().st_uid==os.geteuid()\np.mkdir(mode=0o700)\n", 15)
        with client.open_sftp() as transfer:
            transfer.put(str(archive), remote + '/frontend.tar')
            with transfer.open(remote + '/stage.py', 'wx') as output:
                output.write(worker)
        pid = host.execute(client, f"import pathlib,subprocess\np=pathlib.Path({remote!r})\n"
                           "with (p/'launcher.log').open('xb') as log:\n"
                           " child=subprocess.Popen(['python3',str(p/'stage.py')],stdout=log,stderr=log,start_new_session=True)\n"
                           "print(child.pid)\n", 15).strip()
    print(json.dumps({'source_sha': sha, 'remote': remote, 'pid': pid, 'status': 'RUNNING'}))


def receipt(sha, deployment=False, attempt='1'):
    if len(sha) != 40 or any(c not in '0123456789abcdef' for c in sha):
        raise ValueError('exact source SHA required')
    remote = target(sha, attempt)
    filename = 'deployment.json' if deployment else 'result.json'
    with host.connect() as client:
        result = json.loads(host.execute(client,
            f"import pathlib\nprint((pathlib.Path({remote!r})/{filename!r}).read_text())", 15))
    assert result['source_sha'] == sha
    output = host.ROOT / 'docs/development/knowledge-asset-protection/evidence'
    output = output / ('application-deployment.json' if deployment else 'application-image-stage.json')
    output.write_text(json.dumps(result, indent=2) + '\n', encoding='utf8')
    print(json.dumps(result))
    if result['status'] == 'FAIL':
        raise SystemExit(1)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('sha')
    parser.add_argument('--test-attempt', default='1')
    parser.add_argument('--status', action='store_true')
    parser.add_argument('--attempt', default='1')
    arguments = parser.parse_args()
    if arguments.status:
        receipt(arguments.sha, attempt=arguments.attempt)
    else:
        start(arguments.sha, arguments.test_attempt, arguments.attempt)
