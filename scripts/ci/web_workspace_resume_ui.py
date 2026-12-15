"""Resume the UI stage of a verified task build using a lock-verified npm artifact.

Does not disable TLS checks or change the lockfile. Only the SheetJS tarball
already present in the local npm content cache is admitted by its SHA-512.
"""
import argparse
import base64
import hashlib
import json
import os
from pathlib import Path
import re
import shlex

from office_test_remote import connect


REMOTE = r'''
import base64,hashlib,json,os,pathlib,shutil,socket,subprocess
assert socket.gethostname()=='aqyfzx10' and os.geteuid()==1000
p=pathlib.Path(options['directory'])
cfg=json.loads((p/'build-config.json').read_text())
assert cfg['run_id']==options['run_id'] and cfg['source_sha']==options['source_sha']
for name,digest in cfg['source_sha256'].items():
 assert hashlib.sha256((p/'source'/name).read_bytes()).hexdigest()==digest
artifact=p/'sheetjs.tgz'
assert 'sha512-'+base64.b64encode(hashlib.sha512(artifact.read_bytes()).digest()).decode()==options['integrity']
def image(ref):
 return json.loads(subprocess.check_output(['docker','image','inspect',ref],text=True,timeout=20))[0]
app='knowhub-cross-space-app:'+cfg['run_id']
app_info=image(app)
assert app_info['Config']['Labels']['knowhub.task']=='cross-workspace-qa'
assert app_info['Config']['Labels']['org.opencontainers.image.revision']==cfg['source_sha']
node=image('node:22-bookworm')
nginx='knowhub-cross-space-nginx-base:'+cfg['run_id']
image(nginx)
frontend=p/'source'/'frontend'
build_js="import {build} from 'vite'; await build({css:{preprocessorMaxWorkers:0}});"
shell='npm cache add /deps/sheetjs.tgz --offline --cache /npm-cache && '
shell+='npm ci --prefer-offline --no-audit --no-fund --cache /npm-cache && node --input-type=module -e "$1"'
name='knowhub-web-ui-resume-'+cfg['run_id']
command=['docker','run','--rm','--name',name,'--label','knowhub.task=cross-workspace-qa',
 '--label','knowhub.build='+cfg['run_id'],'--memory','5g','--memory-swap','5g','--cpus','2','--pids-limit','512',
 '-e','NODE_OPTIONS=--max-old-space-size=4096','-e','VITE_IS_DOCKER=true',
 '-e','VITE_FRONTEND_COMMIT='+cfg['source_sha'][:12],'-v',str(frontend)+':/frontend',
 '-v',str(p/'npm-cache')+':/npm-cache','-v',str(artifact)+':/deps/sheetjs.tgz:ro',
 '-w','/frontend',node['Id'],'sh','-c',shell,'build',build_js]
with (p/'frontend-build-resume.txt').open('wb') as log:
 try:
  code=subprocess.run(command,stdout=log,stderr=subprocess.STDOUT,timeout=1800).returncode
 except subprocess.TimeoutExpired:
  info=json.loads(subprocess.check_output(['docker','inspect',name],text=True,timeout=15))[0]
  assert info['Config']['Labels'].get('knowhub.build')==cfg['run_id']
  subprocess.run(['docker','rm','--force',name],capture_output=True,check=True,timeout=30)
  raise RuntimeError('Task UI build exceeded its time bound') from None
if code: raise RuntimeError('Task UI build failed; inspect its log')
context=p/'ui';context.mkdir(exist_ok=True)
shutil.copytree(frontend/'dist',context/'dist',dirs_exist_ok=True)
for filename in ('nginx.conf','nginx-api-proxy.conf','nginx-http.conf','docker-entrypoint.sh'):
 shutil.copy2(frontend/filename,context/filename)
source='FROM '+nginx+'\nLABEL knowhub.task="cross-workspace-qa" org.opencontainers.image.revision="'+cfg['source_sha']+'"\n'
source+='COPY dist /usr/share/nginx/html\nCOPY nginx.conf /etc/nginx/templates/default.conf.template\n'
source+='COPY nginx-api-proxy.conf /etc/nginx/api-proxy.conf\nCOPY nginx-http.conf /etc/nginx/conf.d/00-weknora-http.conf\n'
source+='COPY docker-entrypoint.sh /docker-entrypoint.sh\nRUN chmod +x /docker-entrypoint.sh\n'
source+='ENTRYPOINT ["/docker-entrypoint.sh"]\n'
(context/'Dockerfile').write_text(source)
ui='knowhub-cross-space-ui:'+cfg['run_id']
with (p/'ui-image-resume.txt').open('wb') as log:
 code=subprocess.run(['docker','build','--pull=false','--label','knowhub.task=cross-workspace-qa',
  '-t',ui,str(context)],stdout=log,stderr=subprocess.STDOUT,timeout=180).returncode
if code: raise RuntimeError('Task UI runtime image failed; inspect its log')
print(json.dumps({'status':'PASS','source_sha':cfg['source_sha'],'app_image':app,'frontend_image':ui,
 'app_image_id':app_info['Id'],'frontend_image_id':image(ui)['Id'],
 'binary_sha256':hashlib.sha256((p/'artifacts'/'WeKnora').read_bytes()).hexdigest(),
 'lock_verified_tarball_integrity':options['integrity'],'production_release_build':False,'app_started':False}))
'''


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--build-receipt', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    root = Path(__file__).resolve().parents[2]
    prior = json.loads(args.build_receipt.read_text(encoding='utf-8'))
    run_id, sha = prior['run_id'], prior['source_sha']
    if not re.fullmatch(r'[0-9a-f]{12}', run_id) or not re.fullmatch(r'[0-9a-f]{40}', sha):
        raise ValueError('Expected exact task image build identity')
    directory = '/mnt/sata0/knowhub-feishu-v2-builds/knowhub-web-image-' + run_id
    if prior['remote_directory'] != directory:
        raise ValueError('Unexpected task image directory')
    lock = json.loads((root / 'frontend/package-lock.json').read_text(encoding='utf-8'))
    entry = lock['packages']['node_modules/xlsx']
    if entry['resolved'] != 'https://cdn.sheetjs.com/xlsx-0.20.2/xlsx-0.20.2.tgz':
        raise ValueError('Unexpected dependency route')
    digest = base64.b64decode(entry['integrity'].split('-', 1)[1]).hex()
    artifact = Path(os.environ['LOCALAPPDATA']) / 'npm-cache/_cacache/content-v2/sha512'
    artifact = artifact / digest[:2] / digest[2:4] / digest[4:]
    if hashlib.sha512(artifact.read_bytes()).hexdigest() != digest:
        raise ValueError('Cached dependency does not match the lockfile')
    options = dict(directory=directory, run_id=run_id, source_sha=sha, integrity=entry['integrity'])
    receipt = dict(options, status='FAIL', live_backend_acceptance=False)
    args.output.mkdir(parents=True, exist_ok=True)
    with connect() as client:
        script = 'options=' + repr(options) + '\n' + REMOTE
        compile(script, 'isolated-ui-resume', 'exec')
        with client.open_sftp() as sftp:
            sftp.put(str(artifact), directory + '/sheetjs.tgz')
            with sftp.file(directory + '/resume-ui.py', 'w') as target:
                target.write(script)
        print('Lock-verified cached tarball uploaded; resuming the isolated UI build.', flush=True)
        _, output, error = client.exec_command('python3 -u ' + shlex.quote(directory + '/resume-ui.py'), timeout=1900)
        raw, failure = output.read(), error.read()
        if output.channel.recv_exit_status() == 0:
            receipt.update(json.loads(raw))
        else:
            receipt['runner_error'] = failure.decode('utf-8', 'replace')[-2000:]
        with client.open_sftp() as sftp:
            for name in ('frontend-build-resume', 'ui-image-resume'):
                try:
                    sftp.get(directory + '/' + name + '.txt', str(args.output / (name + '.txt')))
                except FileNotFoundError:
                    pass
    (args.output / 'result.json').write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf-8')
    print(json.dumps({key: receipt.get(key) for key in ('status', 'app_image', 'frontend_image', 'runner_error')}))
    raise SystemExit(0 if receipt['status'] == 'PASS' else 1)


if __name__ == '__main__':
    main()
