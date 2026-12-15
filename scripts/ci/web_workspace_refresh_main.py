"""Verify or activate two exact-main images on the existing isolated QA stack.

Defaults to read-only preflight. --activate replaces only app/frontend images
and revision labels. It never copies secrets, changes fixtures or mutates DBs.
Fixture revalidation is deliberately a separate step after deployment.
"""
import argparse
import datetime
import hashlib
import json
from pathlib import Path
import re
import shlex
import subprocess
import uuid
import textwrap

from office_test_remote import connect


REMOTE = r'''
import copy,hashlib,json,os,pathlib,socket,subprocess,time
assert socket.gethostname()=='aqyfzx10' and os.geteuid()==1000
old=cfg['manifest']; images=cfg['build']; project=old['project']; sha=cfg['source_sha']
directory=pathlib.Path(old['remote_dir']).resolve()
assert directory.parent==pathlib.Path('/mnt/sata0/knowhub-feishu-v2-builds')
assert directory.name==project
compose=pathlib.Path(old['compose_file']).resolve()
assert compose==directory/'compose.json'
assert re.fullmatch(r'[0-9a-f]{40}',sha)
stage='preflight';rollback_attempted=False;rollback_succeeded=False
def digest(data): return hashlib.sha256(data).hexdigest()
def run(command,timeout=30):
 return subprocess.run(command,check=True,capture_output=True,timeout=timeout).stdout
def image(ref): return json.loads(run(['docker','image','inspect',ref]))[0]
def state():
 result={}
 for name in ('app','frontend','postgres','redis','docreader'):
  c=json.loads(run(['docker','inspect',project+'-'+name]))[0]
  labels=c['Config'].get('Labels') or {}
  assert labels.get('knowhub.task')=='cross-workspace-qa'
  assert labels.get('com.docker.compose.project')==project
  assert c['State']['Running']
  result[name]={'id':c['Id'],'image_id':c['Image'],'image_ref':c['Config']['Image'],
   'health':c['State'].get('Health',{}).get('Status'),
   'env_sha256':digest(json.dumps(sorted(c['Config'].get('Env') or [])).encode()),
   'ports':c['NetworkSettings']['Ports']}
 return result
def files():
 result={}
 for p in directory.iterdir():
  if p.is_file() and (p.suffix in ('.env','.yaml','.yml') or p.name=='root-fixture-private.json'):
   result[p.name]=digest(p.read_bytes())
 assert 'root-fixture-private.json' in result
 return result
before=state(); secret_hashes=files(); original=compose.read_bytes()
expected_compose=old.get('compose_sha256_after')
if expected_compose: assert digest(original)==expected_compose
for service,expected in (('app',old.get('app_image_id') or old.get('backend_image_id')),
                         ('frontend',old['frontend_image_id'])):
 assert expected and before[service]['image_id']==expected
 assert before[service]['image_ref']==old['images'][service]
 assert any(p.get('HostIp')=='127.0.0.1' and int(p['HostPort'])==old[service+'_loopback_port']
  for ports in before[service]['ports'].values() if ports for p in ports)
assert before['app']['health']=='healthy'
for service,key in (('app','app_image'),('frontend','frontend_image')):
 candidate=image(images[key]); labels=candidate['Config'].get('Labels') or {}
 assert candidate['Id']==images[key+'_id']
 assert labels.get('knowhub.task')=='cross-workspace-qa'
 assert labels.get('org.opencontainers.image.revision')==sha
parsed=json.loads(original)
assert set(parsed['services'])=={'app','frontend','postgres','redis','docreader'}
updated=copy.deepcopy(parsed)
for service,key in (('app','app_image'),('frontend','frontend_image')):
 updated['services'][service]['image']=images[key]
 labels=updated['services'][service].setdefault('labels',{})
 assert isinstance(labels,dict)
 labels['org.opencontainers.image.revision']=sha
 labels['knowhub.source_sha']=sha
# Prove that every other setting is byte-equivalent after JSON normalization.
comparison=copy.deepcopy(updated)
for service in ('app','frontend'):
 comparison['services'][service]['image']=parsed['services'][service]['image']
 comparison['services'][service]['labels']=parsed['services'][service].get('labels',{})
assert comparison==parsed
result={'status':'PREFLIGHT_PASS','activated':False,'source_sha':sha,'before':before,
 'protected_file_sha256':secret_hashes,'compose_sha256_before':digest(original),
 'only_app_frontend_images_and_revision_labels_change':True,
 'fixture_revalidation_required':True,'final_acceptance_passed':False}
if cfg['activate']:
 stage='activation'
 backup=directory/('compose-before-main-'+cfg['run_id']+'.json')
 with backup.open('xb') as f: f.write(original)
 backup.chmod(0o600)
 replacement=json.dumps(updated,indent=2).encode()+b'\n'
 assert compose.read_bytes()==original
 temporary=directory/('compose-main-'+cfg['run_id']+'.new')
 with temporary.open('xb') as f: f.write(replacement)
 temporary.chmod(0o600);os.replace(temporary,compose)
 try:
  run(['docker','compose','-p',project,'-f',str(compose),'up','-d','--no-deps','app','frontend'],120)
  stage='health_and_identity_validation'
  deadline=time.monotonic()+120
  while True:
   current=state()
   if current['app']['health']=='healthy': break
   assert time.monotonic()<deadline,'new app health timeout'
   time.sleep(1)
  assert current['app']['image_id']==images['app_image_id']
  assert current['frontend']['image_id']==images['frontend_image_id']
  for service in ('postgres','redis','docreader'): assert current[service]==before[service]
  for service in ('app','frontend'):
   assert current[service]['env_sha256']==before[service]['env_sha256']
   assert current[service]['ports']==before[service]['ports']
  assert files()==secret_hashes
  actual=run(['docker','exec',project+'-app','sha256sum','/app/WeKnora']).decode().split()[0]
  assert actual==images['binary_sha256']
  result.update(status='PASS',activated=True,after=current,binary_sha256=actual,
   compose_sha256_after=digest(compose.read_bytes()),rollback_compose=str(backup))
 except Exception:
  rollback_attempted=True;stage='rollback'
  assert compose.read_bytes()==replacement,'unexpected concurrent compose modification'
  rollback=directory/('compose-rollback-'+cfg['run_id']+'.new')
  with rollback.open('xb') as f: f.write(original)
  rollback.chmod(0o600);os.replace(rollback,compose)
  run(['docker','compose','-p',project,'-f',str(compose),'up','-d','--no-deps','app','frontend'],120)
  deadline=time.monotonic()+120
  while True:
   restored=state()
   if restored['app']['health']=='healthy': break
   assert time.monotonic()<deadline,'rollback health timeout'
   time.sleep(1)
  for service in ('app','frontend'):
   assert restored[service]['image_id']==before[service]['image_id']
   assert restored[service]['env_sha256']==before[service]['env_sha256']
   assert restored[service]['ports']==before[service]['ports']
  for service in ('postgres','redis','docreader'): assert restored[service]==before[service]
  assert files()==secret_hashes
  rollback_succeeded=True
  raise
print(json.dumps(result))
'''


def render_remote(cfg):
    prefix = 'import json,re,sys\ncfg=json.loads(' + repr(json.dumps(cfg)) + ')\n'
    wrapper = ('\nexcept Exception as error:\n'
               ' result=globals().get("result",{})\n'
               ' result.update(status="FAIL",failure_kind=type(error).__name__,\n'
               '  failure_stage=globals().get("stage","host_or_path_verification"),\n'
               '  rollback_attempted=globals().get("rollback_attempted",False),\n'
               '  rollback_succeeded=globals().get("rollback_succeeded",False))\n'
               ' print(json.dumps(result));sys.exit(1)\n')
    return prefix + 'try:\n' + textwrap.indent(REMOTE, ' ') + wrapper


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--manifest', type=Path, required=True)
    parser.add_argument('--images', type=Path, required=True)
    parser.add_argument('--source-sha', required=True)
    parser.add_argument('--output-dir', type=Path, required=True)
    parser.add_argument('--activate', action='store_true')
    args = parser.parse_args()
    root = Path(__file__).resolve().parents[2]
    manifest = json.loads(args.manifest.read_text(encoding='utf-8'))
    build = json.loads(args.images.read_text(encoding='utf-8'))
    assert re.fullmatch(r'[0-9a-f]{40}', args.source_sha)
    assert re.fullmatch(r'knowhub-cross-space-live-[a-z0-9-]{4,24}', manifest['project'])
    assert manifest['started'] and manifest['knowhub_web_knowledge_scope_enabled'] is True
    assert build['status'] == 'PASS' and build['source_sha'] == args.source_sha
    assert build['app_started'] is False
    assert subprocess.check_output(['git', 'rev-parse', 'origin/main'], cwd=root).decode().strip() == args.source_sha
    # No implicit schema/dependency upgrade is allowed during this two-image refresh.
    subprocess.run(['git', 'diff', '--exit-code', manifest['backend_source_sha'] + '..' + args.source_sha,
                    '--', 'migrations', 'go.mod', 'go.sum'], cwd=root, check=True)
    args.output_dir.mkdir(parents=True, exist_ok=True)
    if any(args.output_dir.iterdir()):
        raise ValueError('Use a new output directory; earlier deployment evidence must remain intact')
    # Build receipts retain thousands of source hashes locally. SSH exec only
    # needs these immutable deployment identities, not the full evidence map.
    deployment_images = {key: build[key] for key in (
        'source_sha', 'app_image', 'app_image_id', 'frontend_image', 'frontend_image_id', 'binary_sha256')}
    cfg = {'manifest': manifest, 'build': deployment_images, 'source_sha': args.source_sha,
           'activate': args.activate, 'run_id': uuid.uuid4().hex[:12]}
    receipt = {'status': 'FAIL', 'source_sha': args.source_sha, 'activated': False,
               'fixture_revalidation_required': True, 'final_acceptance_passed': False,
               'started_at_utc': datetime.datetime.now(datetime.timezone.utc).isoformat()}
    try:
        script = render_remote(cfg)
        with connect() as client:
            _, output, error = client.exec_command('python3 -u -c ' + shlex.quote(script), timeout=420)
            raw, failure = output.read(), error.read()
            code = output.channel.recv_exit_status()
            receipt['remote_stderr_sha256'] = hashlib.sha256(failure).hexdigest()
            receipt.update(json.loads(raw))
            if code:
                raise RuntimeError('Main refresh failed; protected remote state was not printed')
        if receipt['activated']:
            refreshed = dict(manifest)
            refreshed['images'] = dict(manifest['images'], app=build['app_image'], frontend=build['frontend_image'])
            refreshed.update(source_sha=args.source_sha, backend_source_sha=args.source_sha,
                             frontend_source_sha=args.source_sha, frontend_image_revision=args.source_sha,
                             previous_backend_source_sha=manifest['backend_source_sha'],
                             previous_frontend_source_sha=manifest['frontend_source_sha'],
                             app_image_id=build['app_image_id'], backend_image_id=build['app_image_id'],
                             frontend_image_id=build['frontend_image_id'],
                             binary_sha256=build['binary_sha256'],
                             app_container_id=receipt['after']['app']['id'],
                             frontend_container_id=receipt['after']['frontend']['id'],
                             fixture_origin_source_sha=manifest.get('fixture_origin_source_sha', manifest['source_sha']),
                             fixture_revalidation_required=True, final_acceptance_passed=False,
                             compose_sha256_after=receipt['compose_sha256_after'])
            (args.output_dir / 'refreshed-stack-manifest.json').write_text(json.dumps(refreshed, indent=2) + '\n', encoding='utf-8')
    except Exception as error:
        receipt['failure'] = str(error) or type(error).__name__
        raise
    finally:
        receipt['finished_at_utc'] = datetime.datetime.now(datetime.timezone.utc).isoformat()
        (args.output_dir / 'refresh-result.json').write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf-8')
    print(json.dumps({key: receipt[key] for key in ('status', 'activated', 'source_sha', 'final_acceptance_passed')}))


if __name__ == '__main__':
    main()
