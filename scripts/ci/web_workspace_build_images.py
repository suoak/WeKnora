"""Build exact committed sources into isolated QA images; never start an app.

The app reuses an existing test runtime's dependencies, with a new Go binary,
config, migrations and scripts. This is an acceptance image, not a production
release build. Container credentials and environment are never copied.
"""
import argparse
import base64
import datetime
import hashlib
import io
import json
import os
from pathlib import Path
import re
import shlex
import subprocess
import tarfile
import tempfile
import uuid

from office_test_remote import connect


REMOTE = r'''
import hashlib,json,os,pathlib,socket,subprocess,tarfile
assert socket.gethostname()=='aqyfzx10' and os.geteuid()==1000
p=pathlib.Path(cfg['directory'])
assert p.parent==pathlib.Path('/mnt/sata0/knowhub-feishu-v2-builds')
assert hashlib.sha256((p/'source.tar.gz').read_bytes()).hexdigest()==cfg['archive_sha256']
assert hashlib.sha512((p/'sheetjs.tgz').read_bytes()).hexdigest()==cfg['sheetjs_sha512']
with tarfile.open(p/'source.tar.gz') as archive:
 assert all(m.isfile() and not m.name.startswith('/') and '..' not in pathlib.PurePosixPath(m.name).parts for m in archive.getmembers())
 archive.extractall(p/'source')
for name,digest in cfg['source_sha256'].items():
 assert hashlib.sha256((p/'source'/name).read_bytes()).hexdigest()==digest
def inspect_image(ref):
 return json.loads(subprocess.check_output(['docker','image','inspect',ref],text=True,timeout=20))[0]
builder=inspect_image('knowhub-cross-space-test:6c67ad5be33c')
assert builder['Config']['Labels'].get('knowhub.task')=='cross-workspace-qa'
if cfg.get('runtime_base_image'):
 runtime=inspect_image(cfg['runtime_base_image'])
 assert runtime['Config']['Labels'].get('knowhub.task')=='cross-workspace-qa'
else:
 existing=json.loads(subprocess.check_output(['docker','inspect','knowhub-asset-p0-app-301a0aa1bb35'],text=True,timeout=20))[0]
 assert existing['State']['Running']
 runtime=inspect_image(existing['Image'])
node=inspect_image('node:22-bookworm')
nginx=inspect_image('nginx:1.30.3-alpine')
runtime_tag='knowhub-cross-space-runtime-base:'+cfg['run_id']
nginx_tag='knowhub-cross-space-nginx-base:'+cfg['run_id']
subprocess.run(['docker','tag',runtime['Id'],runtime_tag],check=True,timeout=20)
subprocess.run(['docker','tag',nginx['Id'],nginx_tag],check=True,timeout=20)
assert inspect_image(runtime_tag)['Id']==runtime['Id']
assert inspect_image(nginx_tag)['Id']==nginx['Id']
artifact=p/'artifacts';artifact.mkdir()
labels=['--label','knowhub.task=cross-workspace-qa','--label','knowhub.build='+cfg['run_id']]
cache=pathlib.Path('/mnt/sata0/knowhub-feishu-v2-builds/knowhub-cross-space-linux-d0a1a87328c6/.go-cache')
assert cache.is_dir()
def run(name,command,timeout):
 with (p/(name+'.txt')).open('wb') as output:
  try:
   result=subprocess.run(command,stdout=output,stderr=subprocess.STDOUT,timeout=timeout)
  except subprocess.TimeoutExpired:
   if name in ('go-build','frontend-build'):
    container='knowhub-web-build-'+cfg['run_id']+'-'+name
    check=subprocess.run(['docker','inspect',container],capture_output=True,text=True,timeout=20)
    if check.returncode==0:
     current=json.loads(check.stdout)[0]
     if current['Config']['Labels'].get('knowhub.build')==cfg['run_id']:
      subprocess.run(['docker','rm','--force',container],capture_output=True,check=True,timeout=30)
   raise
 if result.returncode: raise RuntimeError(name+' failed; inspect its task-owned log')
ldflags='-s -w -X github.com/Tencent/WeKnora/internal/handler.CommitID='+cfg['source_sha']
ldflags+=' -X github.com/Tencent/WeKnora/internal/handler.Version=cross-workspace-acceptance'
ldflags+=' -X google.golang.org/protobuf/reflect/protoregistry.conflictPolicy=warn'
run('go-build',['docker','run','--rm','--name','knowhub-web-build-'+cfg['run_id']+'-go-build',*labels,
 '--memory','6g','--memory-swap','6g','--cpus','2','--pids-limit','512','--user','1000:1000',
 '-e','GOMAXPROCS=2','-e','GOCACHE=/cache','-e','CGO_ENABLED=1',
 '-v',str(p/'source')+':/source','-v',str(artifact)+':/artifacts',
 '-v',str(cache)+':/cache','-v','/home/aqyfzx/go/pkg/mod:/go/pkg/mod','-w','/source',
 builder['Id'],'go','build','-p','1','-ldflags',ldflags,'-o','/artifacts/WeKnora','./cmd/server'],1200)
app_context=p/'app';app_context.mkdir()
import shutil
shutil.copy2(artifact/'WeKnora',app_context/'WeKnora')
for directory in ('config','migrations','scripts'):
 shutil.copytree(p/'source'/directory,app_context/directory)
dockerfile='FROM '+runtime_tag+'\n'
dockerfile+='LABEL knowhub.task="cross-workspace-qa" org.opencontainers.image.revision="'+cfg['source_sha']+'"\n'
dockerfile+='WORKDIR /app\nCOPY --chown=appuser:appuser WeKnora ./WeKnora\n'
for directory in ('config','migrations','scripts'):
 dockerfile+='COPY --chown=appuser:appuser '+directory+' ./'+directory+'\n'
dockerfile+='USER root\nRUN chmod +x /app/WeKnora /app/scripts/*.sh\n'
dockerfile+='ENTRYPOINT ["/app/scripts/docker-entrypoint.sh"]\nCMD ["/app/WeKnora"]\n'
(app_context/'Dockerfile').write_text(dockerfile)
app_image='knowhub-cross-space-app:'+cfg['run_id']
run('app-image',['docker','build','--pull=false','--memory','2g','--cpu-period','100000','--cpu-quota','200000',
 '--label','knowhub.task=cross-workspace-qa','-t',app_image,str(app_context)],300)
frontend=p/'source'/'frontend'
build_js="import {build} from 'vite'; await build({css:{preprocessorMaxWorkers:0}});"
frontend_command=['sh','-c','npm cache add /deps/sheetjs.tgz --offline --cache /npm-cache && '
 'npm ci --prefer-offline --no-audit --no-fund --cache /npm-cache && '
 'node --input-type=module -e "$1"','build',build_js]
run('frontend-build',['docker','run','--rm','--name','knowhub-web-build-'+cfg['run_id']+'-frontend-build',*labels,
 '--memory','5g','--memory-swap','5g','--cpus','2','--pids-limit','512',
 '-e','NODE_OPTIONS=--max-old-space-size=4096','-e','VITE_IS_DOCKER=true',
 '-e','VITE_FRONTEND_COMMIT='+cfg['source_sha'][:12],'-v',str(frontend)+':/frontend',
 '-v',str(p/'npm-cache')+':/npm-cache','-v',str(p/'sheetjs.tgz')+':/deps/sheetjs.tgz:ro',
 '-w','/frontend',node['Id'],*frontend_command],1800)
ui_context=p/'ui';ui_context.mkdir()
shutil.copytree(frontend/'dist',ui_context/'dist')
for filename in ('nginx.conf','nginx-api-proxy.conf','nginx-http.conf','docker-entrypoint.sh'):
 shutil.copy2(frontend/filename,ui_context/filename)
ui_dockerfile='FROM '+nginx_tag+'\nLABEL knowhub.task="cross-workspace-qa" org.opencontainers.image.revision="'+cfg['source_sha']+'"\n'
ui_dockerfile+='COPY dist /usr/share/nginx/html\nCOPY nginx.conf /etc/nginx/templates/default.conf.template\n'
ui_dockerfile+='COPY nginx-api-proxy.conf /etc/nginx/api-proxy.conf\nCOPY nginx-http.conf /etc/nginx/conf.d/00-weknora-http.conf\n'
ui_dockerfile+='COPY docker-entrypoint.sh /docker-entrypoint.sh\nRUN chmod +x /docker-entrypoint.sh\n'
ui_dockerfile+='ENTRYPOINT ["/docker-entrypoint.sh"]\n'
(ui_context/'Dockerfile').write_text(ui_dockerfile)
ui_image='knowhub-cross-space-ui:'+cfg['run_id']
run('ui-image',['docker','build','--pull=false','--memory','1g','--cpu-period','100000','--cpu-quota','100000',
 '--label','knowhub.task=cross-workspace-qa','-t',ui_image,str(ui_context)],180)
result={'status':'PASS','source_sha':cfg['source_sha'],'app_image':app_image,'frontend_image':ui_image,
 'app_image_id':inspect_image(app_image)['Id'],'frontend_image_id':inspect_image(ui_image)['Id'],
 'runtime_base_image_id':runtime['Id'],'builder_image_id':builder['Id'],'node_image_id':node['Id'],
 'nginx_image_id':nginx['Id'],'binary_sha256':hashlib.sha256((artifact/'WeKnora').read_bytes()).hexdigest(),
 'acceptance_only':True,'production_release_build':False,'app_started':False}
(p/'result.json').write_text(json.dumps(result,indent=2)+'\n')
print(json.dumps(result))
'''


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--source', required=True)
    parser.add_argument('--output', required=True, type=Path)
    parser.add_argument('--runtime-base-image', help='Immutable existing task image ID for a reproducible main refresh')
    args = parser.parse_args()
    root = Path(__file__).resolve().parents[2]
    sha = subprocess.check_output(['git', 'rev-parse', '--verify', args.source + '^{commit}'], cwd=root).decode().strip()
    run_id = uuid.uuid4().hex[:12]
    directory = '/mnt/sata0/knowhub-feishu-v2-builds/knowhub-web-image-' + run_id
    cfg = {'source_sha': sha, 'run_id': run_id, 'directory': directory, 'source_sha256': {}}
    if args.runtime_base_image:
        if not re.fullmatch(r'sha256:[0-9a-f]{64}', args.runtime_base_image):
            raise ValueError('Runtime base must be an immutable task image ID')
        cfg['runtime_base_image'] = args.runtime_base_image
    lock = json.loads(subprocess.check_output(['git', 'show', sha + ':frontend/package-lock.json'], cwd=root))
    dependency = lock['packages']['node_modules/xlsx']
    if dependency['resolved'] != 'https://cdn.sheetjs.com/xlsx-0.20.2/xlsx-0.20.2.tgz':
        raise ValueError('Unexpected SheetJS dependency route')
    algorithm, encoded = dependency['integrity'].split('-', 1)
    if algorithm != 'sha512':
        raise ValueError('SheetJS SHA512 lock integrity required')
    digest = base64.b64decode(encoded, validate=True).hex()
    sheetjs = Path(os.environ['LOCALAPPDATA']) / 'npm-cache/_cacache/content-v2/sha512' / digest[:2] / digest[2:4] / digest[4:]
    if not sheetjs.is_file() or hashlib.sha512(sheetjs.read_bytes()).hexdigest() != digest:
        raise ValueError('Cached SheetJS tarball does not match the committed lockfile')
    cfg['sheetjs_sha512'] = digest
    args.output.mkdir(parents=True, exist_ok=True)
    receipt = {'status': 'FAIL', 'source_sha': sha, 'run_id': run_id, 'remote_directory': directory,
               'started_at_utc': datetime.datetime.now(datetime.timezone.utc).isoformat(),
               'live_backend_acceptance': False}
    receipt['dependency_integrity'] = {'sheetjs_integrity': dependency['integrity'],
                                     'cache_tarball_verified': True, 'tls_verification_disabled': False}
    with tempfile.TemporaryDirectory(prefix='knowhub-web-image-') as temporary:
        archive_path = Path(temporary) / 'source.tar.gz'
        source_paths = ['cmd', 'internal', 'docreader/client', 'docreader/proto', 'third_party', 'config', 'migrations',
                        'scripts', 'frontend', 'go.mod', 'go.sum', 'docs/docs.go']
        # Archive repository LF bytes even when the invoking Windows checkout
        # uses core.autocrlf; dependency integrity and Linux provenance must
        # describe the same committed files, not checkout newline conversion.
        # A streaming tar reader may stop at its end marker before consuming
        # git's trailing padding. Waiting on that producer can deadlock on a
        # full Windows pipe. Spool the bounded local source archive first.
        raw_archive = Path(temporary) / 'committed-source.tar'
        with raw_archive.open('wb') as raw:
            subprocess.run(['git', '-c', 'core.autocrlf=false', 'archive', sha, '--', *source_paths],
                           cwd=root, stdout=raw, check=True, timeout=120)
        with tarfile.open(raw_archive, 'r:') as original, tarfile.open(archive_path, 'w:gz') as packed:
            for entry in original:
                name = entry.name
                included = name in ('go.mod', 'go.sum') or name.startswith((
                    'cmd/', 'internal/', 'docreader/client/', 'docreader/proto/', 'pkg/',
                    'third_party/', 'config/', 'migrations/', 'scripts/', 'frontend/'))
                included = included or (name.startswith('docs/') and name.count('/') == 1 and name.endswith('.go'))
                if not included or not entry.isfile() or Path(name).name.startswith('.env'):
                    continue
                data = original.extractfile(entry).read()
                cfg['source_sha256'][name] = hashlib.sha256(data).hexdigest()
                packed.addfile(entry, io.BytesIO(data))
        cfg['archive_sha256'] = hashlib.sha256(archive_path.read_bytes()).hexdigest()
        receipt.update(archive_sha256=cfg['archive_sha256'], source_sha256=cfg['source_sha256'])
        with connect() as client:
            setup = 'import os,socket,pathlib\nassert socket.gethostname()=="aqyfzx10" and os.geteuid()==1000\n'
            setup += 'p=pathlib.Path(' + repr(directory) + '); assert not p.exists(); p.mkdir(mode=0o700)\n'
            _, output, _ = client.exec_command('python3 -c ' + shlex.quote(setup), timeout=30)
            if output.channel.recv_exit_status():
                raise RuntimeError('Isolated image workspace setup failed')
            with client.open_sftp() as sftp:
                sftp.put(str(archive_path), directory + '/source.tar.gz')
                sftp.put(str(sheetjs), directory + '/sheetjs.tgz')
                with sftp.file(directory + '/build-config.json', 'w') as config_file:
                    config_file.write(json.dumps(cfg))
                script = ('import json,pathlib\n'
                          'cfg=json.loads(pathlib.Path(__file__).with_name("build-config.json").read_text())\n' + REMOTE)
                with sftp.file(directory + '/build.py', 'w') as script_file:
                    script_file.write(script)
            print('Exact committed snapshot uploaded; building isolated acceptance images.', flush=True)
            _, output, error = client.exec_command('python3 -u ' + shlex.quote(directory + '/build.py'), timeout=3600)
            raw, failure = output.read(), error.read()
            code = output.channel.recv_exit_status()
            if code == 0:
                receipt.update(json.loads(raw))
            else:
                receipt['runner_error'] = failure.decode('utf-8', 'replace')[-2000:]
            with client.open_sftp() as sftp:
                for name in ('go-build', 'app-image', 'frontend-build', 'ui-image'):
                    try:
                        sftp.get(directory + '/' + name + '.txt', str(args.output / (name + '.txt')))
                    except FileNotFoundError:
                        pass
    receipt['finished_at_utc'] = datetime.datetime.now(datetime.timezone.utc).isoformat()
    (args.output / 'result.json').write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf-8')
    print(json.dumps({key: receipt.get(key) for key in ('status', 'run_id', 'app_image', 'frontend_image', 'runner_error')}))
    raise SystemExit(0 if receipt['status'] == 'PASS' else 1)


if __name__ == '__main__':
    main()
