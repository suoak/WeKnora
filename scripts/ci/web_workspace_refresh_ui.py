"""Rebuild the isolated task frontend from an exact commit and refresh ONLY its service.

Safety invariants:
- Remote access uses the existing pinned CurrentUser-DPAPI connector and verifies
  remote hostname/uid before every operation.
- Source comes exclusively from `git archive <commit> -- frontend`; the archive,
  every extracted file, the lockfile and the SheetJS tarball are SHA-verified.
- Build/test containers carry label `knowhub.task=cross-workspace-qa` and a unique
  build id, are CPU/memory/PID bounded, and are cleaned only by exact name after
  verifying the label.
- The live stack is verified (labels, old image/container IDs, compose hash,
  ports, backend health, file hashes) before any mutation. The ONLY stack mutation
  is `services.frontend.image` in the task compose file followed by
  `docker compose up -d --no-deps frontend`. Backend/DB/members/models/keys and
  the original stack manifest are never modified.
- No secrets are read into or written by this helper.
"""

from __future__ import annotations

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
import sys
import tarfile
import tempfile
import uuid

SCRIPT_DIR = Path(__file__).resolve().parent
REPO_ROOT = SCRIPT_DIR.parents[1]
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

from cross_workspace_live_common import (  # noqa: E402
    REMOTE_BUILDS_ROOT,
    REMOTE_HOST_ASSERT,
    connect,
    redact_text,
    utc_now_iso,
)

PROJECT = "knowhub-cross-space-live-qa-bc3361b2"
STACK_DIR = REMOTE_BUILDS_ROOT + "/" + PROJECT
BACKEND_SOURCE_SHA = "bc3361b2f9837d680dcad997f8d31486efc7490b"
DEFAULT_FRONTEND_REF = "d40db02a5367de51728bc79e9b90b17f3cc7d46e"
# Baseline is the current isolated stack refreshed with 74520b88 (see
# ui-source-preview-fix/refreshed-stack-manifest.json).
OLD_FRONTEND_IMAGE = "knowhub-cross-space-ui:ui-source-preview-fix-0998f5f44b35"
OLD_FRONTEND_IMAGE_ID = "sha256:983fa2deef7ff41f337fe8708985771a41b5d7d1e243c62d9dfc4352f39018fc"
OLD_FRONTEND_REVISION = "74520b881174ffbdcf0266c72ff369d8c9c5e3cc"
OLD_FRONTEND_CONTAINER_ID = "1818aa554e2e6809dc0269349b42c4a62ba02a21f521183f12c124e4fad186c5"
OLD_COMPOSE_SHA256 = "589f13396e87f8665e57de0b04a503a3c8961153f488233f370f2fffdb486f18"
ORIGINAL_MANIFEST_FRONTEND_IMAGE = "knowhub-cross-space-ui:f1cdb4db6190"
ORIGINAL_MANIFEST_SHA256 = "42273906d474dc8d5a68a7906ba4f485029ae7ef132f326d093e1676e181769b"
BASELINE_REFRESHED_MANIFEST_REL = "docs/qa/cross-workspace/live-acceptance/ui-source-preview-fix/refreshed-stack-manifest.json"
BASELINE_REFRESHED_MANIFEST_SHA256 = "c9f840f4f43d66d020a3ec44b14059952c3da1f4c883c1b20278d1e1763e0828"
ALLOWED_FRONTEND_REFS = {
    "d40db02a5367de51728bc79e9b90b17f3cc7d46e": "ui-manual-preview",
    "babc82cc421ea1e9a6656b68077f886e010cafdb": "ui-manual-preview-babc",
    "74520b881174ffbdcf0266c72ff369d8c9c5e3cc": "ui-source-preview-fix",
    "cd9b8781620a32d0edbaec40c2698c3c2a2c2329": "ui-refresh-cd9",
}
APP_IMAGE = "knowhub-cross-space-app:f1cdb4db6190"
APP_IMAGE_ID = "sha256:f8325610bda19a3731d553699927b6652c1689d3a603a79fa347d5db22e12aa0"
APP_CONTAINER_ID = "2c244be649ef41227147d6c1bb2c1ec631c6acf1e1ba1efcbc0feadf8e433a5e"
POSTGRES_CONTAINER_ID = "73fe77f7402d7e4f03a49b1dd35ed47840ccee96420eba6651228a3022df804a"
REDIS_CONTAINER_ID = "35be08e9413fe806e77a5968c6f17e9a30cb22fff8bb5c49c1f8a3f84cf80793"
DOCREADER_CONTAINER_ID = "9bf477848e48734c60164265678a602b27a9d5e29934b930fbb7dc5a1e23229f"
NETWORK_ID = "f94489e6f0e1354973140e7b67ab1a23d2ff9aa5f4615247421d0c6fecb1b04f"
APP_PORT = 39880
FRONTEND_PORT = 39881
NODE_IMAGE_ID = "sha256:6622b5ce13429346f91fcdb936ec2e026ccc28465409fd25b7f79c623e7a20af"
NGINX_IMAGE = "nginx:1.30.3-alpine"
NGINX_IMAGE_ID = "sha256:d0701bd41f8279135aa6c81e23fbcdae7bcc3df591c47741405412a8dcdb2eab"
OLD_BUILD_DIR = REMOTE_BUILDS_ROOT + "/knowhub-web-image-f1cdb4db6190"
KEY_FILE_SHA256 = {
    "frontend/package-lock.json": "544103264927b5df323d9a093512ff80cb2abd027f79749bb5d42e46ad23bf4f",
    "frontend/src/components/Input-field.vue": "5f8018468c52722aa3c2ff916af30961c754e77bf2d60975c7c16d138c80f6d0",
    "frontend/package.json": "656e12b0e43eaae577e00b07346499ecb0d2a863f30e302660fe178ff4459b33",
}
TARGETED_TEST_FILES = [
    "src/types/knowledgeScope.test.ts",
    "src/utils/hostWorkspace.test.ts",
    "src/utils/webKnowledgeScopeSubmission.test.ts",
    "src/stores/knowledgeScopeSession.test.ts",
    "src/api/chat/knowledgeScopeCatalog.test.ts",
    "src/components/WorkspaceScopeSelector.test.mjs",
    "src/components/Input-field.browser.test.mjs",
    "src/components/Input-field.focus.test.mjs",
    "src/components/Input-field.agent-switch.test.mjs",
    "src/utils/referenceSources.test.mjs",
    "src/utils/agent-mode.test.mjs",
    "src/components/css/chat-citations.test.mjs",
    "src/views/chat/components/AgentStreamDisplay.style.test.mjs",
    "src/views/chat/components/AgentStreamDisplay.sourceAccess.test.ts",
    "src/components/ChatReferenceSourceView.manualPreview.test.ts",
    "src/views/chat/components/answerToolbarCompletion.test.mjs",
]

BUILD_REMOTE = r'''
import base64, hashlib, json, os, pathlib, shutil, socket, subprocess, tarfile, time, urllib.request

assert socket.gethostname() == 'aqyfzx10' and os.geteuid() == 1000
p = pathlib.Path(__file__).resolve().parent
opts = json.loads((p / 'refresh-options.json').read_text())
cfg = opts['cfg']
exp = cfg['expected_stack']
assert str(p) == cfg['directory'], 'unexpected remote directory'
assert p.parent == pathlib.Path('/mnt/sata0/knowhub-feishu-v2-builds'), 'outside task build root'

def inspect_container(name):
    return json.loads(subprocess.check_output(['docker', 'inspect', name], text=True, timeout=20))[0]

def inspect_image(ref):
    return json.loads(subprocess.check_output(['docker', 'image', 'inspect', ref], text=True, timeout=20))[0]

def sha_file(path):
    return hashlib.sha256(pathlib.Path(path).read_bytes()).hexdigest()

def http_check(url):
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    with opener.open(url, timeout=15) as resp:
        data = resp.read(65536)
        return {'status': resp.status, 'bytes_len': len(data), 'sha256': hashlib.sha256(data).hexdigest()}

def stack_state():
    app = inspect_container(exp['project'] + '-app')
    frontend = inspect_container(exp['project'] + '-frontend')
    postgres = inspect_container(exp['project'] + '-postgres')
    redis = inspect_container(exp['project'] + '-redis')
    docreader = inspect_container(exp['project'] + '-docreader')
    def brief(c):
        labels = c['Config'].get('Labels') or {}
        return {
            'Id': c['Id'], 'Image': c['Image'], 'ConfigImage': c['Config']['Image'],
            'Running': c['State'].get('Running'),
            'Health': (c['State'].get('Health') or {}).get('Status'),
            'Labels': {k: labels.get(k) for k in (
                'knowhub.task', 'knowhub.run_id', 'knowhub.source_sha',
                'com.docker.compose.project', 'com.docker.compose.service',
                'com.docker.compose.config-hash', 'com.docker.compose.image',
                'org.opencontainers.image.revision', 'knowhub.frontend_source_sha')},
            'Ports': c['NetworkSettings'].get('Ports'),
            'Mounts': [{'Type': m.get('Type'), 'Name': m.get('Name'), 'Source': m.get('Source'),
                        'Destination': m.get('Destination')} for m in c.get('Mounts', [])],
        }
    return {'app': brief(app), 'frontend': brief(frontend), 'postgres': brief(postgres),
            'redis': brief(redis), 'docreader': brief(docreader)}

def verify_stack_pre():
    sd = pathlib.Path(exp['stack_dir'])
    assert sd == p.parent / exp['project'], 'unexpected stack dir'
    compose = sd / 'compose.json'
    assert oct(compose.stat().st_mode & 0o777) == '0o600', 'compose mode mismatch'
    compose_sha = sha_file(compose)
    assert compose_sha == exp['old_compose_sha256'], 'compose hash mismatch before mutation'
    compose_obj = json.loads(compose.read_text())
    assert compose_obj['services']['frontend']['image'] == exp['old_frontend_image'], 'compose frontend image mismatch'
    manifest_path = sd / 'stack-manifest.json'
    manifest_sha = sha_file(manifest_path)
    manifest = json.loads(manifest_path.read_text())
    assert manifest['project'] == exp['project']
    assert manifest['source_sha'] == exp['backend_source_sha']
    assert manifest['remote_dir'] == exp['stack_dir']
    assert manifest['app_loopback_port'] == exp['app_port'] and manifest['frontend_loopback_port'] == exp['frontend_port']
    assert manifest['images']['app'] == exp['app_image'] and manifest['images']['frontend'] == exp['original_manifest_frontend_image']
    assert manifest_sha == exp['original_manifest_sha256'], 'original stack manifest hash mismatch'
    state = stack_state()
    for name, expected_id in (('app', exp['app_container_id']), ('frontend', exp['old_frontend_container_id']),
                              ('postgres', exp['postgres_container_id']), ('redis', exp['redis_container_id']),
                              ('docreader', exp['docreader_container_id'])):
        assert state[name]['Running'] is True, name + ' not running'
        assert state[name]['Id'] == expected_id, name + ' container id mismatch'
        assert state[name]['Labels']['knowhub.task'] == 'cross-workspace-qa', name + ' task label mismatch'
        assert state[name]['Labels']['com.docker.compose.project'] == exp['project'], name + ' project label mismatch'
        assert state[name]['Labels']['knowhub.source_sha'] == exp['backend_source_sha'], name + ' source label mismatch'
    assert state['app']['ConfigImage'] == exp['app_image'] and state['app']['Image'] == exp['app_image_id']
    assert state['app']['Health'] == 'healthy', 'app not healthy'
    assert state['frontend']['ConfigImage'] == exp['old_frontend_image']
    assert state['frontend']['Image'] == exp['old_frontend_image_id']
    assert state['frontend']['Labels']['org.opencontainers.image.revision'] == exp['old_frontend_revision']
    assert state['frontend']['Labels']['knowhub.frontend_source_sha'] == exp['old_frontend_revision']
    assert state['frontend']['Labels']['com.docker.compose.image'] == exp['old_frontend_image_id']
    for name, port_key, port in (('app', '8080/tcp', exp['app_port']), ('frontend', '80/tcp', exp['frontend_port'])):
        entries = state[name]['Ports'].get(port_key) or []
        assert any(e.get('HostIp') == '127.0.0.1' and int(e.get('HostPort') or 0) == port for e in entries), name + ' port mismatch'
    assert state['frontend']['Mounts'] == [], 'frontend has unexpected mounts'
    net_id = subprocess.check_output(['docker', 'network', 'inspect', exp['project'] + '-net', '--format', '{{.Id}}'], text=True, timeout=20).strip()
    assert net_id == exp['network_id'], 'network id mismatch'
    file_hashes = {}
    for fname in ('app.env', 'postgres.env', 'config.yaml', 'redis.conf', 'root-fixture-private.json', 'stack-manifest.json'):
        file_hashes[fname] = sha_file(sd / fname)
    health = http_check('http://127.0.0.1:%d/health' % exp['app_port'])
    assert health['status'] == 200, 'app health endpoint failed'
    front = http_check('http://127.0.0.1:%d/' % exp['frontend_port'])
    assert front['status'] == 200, 'frontend root failed'
    return {'containers': state, 'compose_sha256': compose_sha, 'manifest_sha256': manifest_sha,
            'file_sha256': file_hashes, 'network_id': net_id, 'app_health': health, 'frontend_root': front,
            'frontend_config_hash': state['frontend']['Labels']['com.docker.compose.config-hash']}

def run_node_container(name, command, timeout, log_path):
    node = inspect_image('node:22-bookworm')
    assert node['Id'] == cfg['node_image_id'], 'unexpected node image'
    cmd = ['docker', 'run', '--rm', '--name', name,
           '--label', 'knowhub.task=cross-workspace-qa', '--label', 'knowhub.build=' + cfg['run_id'],
           '--memory', '5g', '--memory-swap', '5g', '--cpus', '2', '--pids-limit', '512',
           '-e', 'NODE_OPTIONS=--max-old-space-size=4096', '-e', 'VITE_IS_DOCKER=true',
           '-e', 'VITE_FRONTEND_COMMIT=' + cfg['frontend_source_sha'][:12],
           '-v', str(p / 'source' / 'frontend') + ':/frontend',
           '-w', '/frontend', node['Id'], *command]
    started = time.monotonic()
    with open(log_path, 'wb') as log:
        try:
            rc = subprocess.run(cmd, stdout=log, stderr=subprocess.STDOUT, timeout=timeout).returncode
            timed_out = False
        except subprocess.TimeoutExpired:
            rc = 124
            timed_out = True
            check = subprocess.run(['docker', 'inspect', name], capture_output=True, text=True, timeout=20)
            if check.returncode == 0:
                current = json.loads(check.stdout)[0]
                if current['Config']['Labels'].get('knowhub.build') == cfg['run_id']:
                    subprocess.run(['docker', 'rm', '--force', name], capture_output=True, check=True, timeout=30)
    return {'exit_code': rc, 'timed_out': timed_out, 'elapsed_ms': round((time.monotonic() - started) * 1000),
            'log': pathlib.Path(log_path).name}

result = {'status': 'FAIL', 'run_id': cfg['run_id'], 'remote_directory': str(p),
          'frontend_source_sha': cfg['frontend_source_sha'], 'backend_source_sha': cfg['backend_source_sha'],
          'ui_image': cfg['ui_image']}

# 1) Verify the live stack before doing anything expensive.
result['stack_pre'] = verify_stack_pre()

# 2) Verify and extract the exact commit archive.
archive = p / 'source.tar.gz'
archive_sha = sha_file(archive)
assert archive_sha == cfg['archive_sha256'], 'archive sha256 mismatch'
source = p / 'source'
if not source.exists():
    source.mkdir(mode=0o700)
    with tarfile.open(archive) as tf:
        for member in tf.getmembers():
            if member.isdir():
                continue
            assert member.isfile(), 'archive contains non-regular entry'
            name = member.name
            pure = pathlib.PurePosixPath(name)
            assert name.startswith('frontend/') and not name.startswith('/') and '..' not in pure.parts, 'unsafe archive path'
            assert not pure.name.startswith('.env'), 'env file unexpectedly present'
            target = source / name
            target.parent.mkdir(parents=True, exist_ok=True, mode=0o755)
            with tf.extractfile(member) as src, open(target, 'wb') as dst:
                shutil.copyfileobj(src, dst)
            os.chmod(target, member.mode & 0o777)
for name, digest in cfg['source_sha256'].items():
    assert sha_file(source / name) == digest, 'extracted source hash mismatch: ' + name
frontend = source / 'frontend'
assert sha_file(frontend / 'package-lock.json') == cfg['lock_sha256']
assert sha_file(frontend / 'package.json') == cfg['key_file_sha256']['frontend/package.json']
assert sha_file(frontend / 'src' / 'components' / 'Input-field.vue') == cfg['input_field_sha256']
input_field_text = (frontend / 'src' / 'components' / 'Input-field.vue').read_text(encoding='utf-8')
watcher_marker = 'watch([selectedAgentId, () => settingsStore.selectedAgentSourceTenantId], async'
assert input_field_text.count(watcher_marker) == 1, 'unexpected shared-agent watcher count'
assert input_field_text.index('const isExcludedLegacyScope = computed') < input_field_text.index(watcher_marker)
assert input_field_text.index('const webScopeValidation = computed') < input_field_text.index(watcher_marker)
result['source'] = {'archive_sha256': archive_sha, 'file_count': len(cfg['source_sha256']),
                    'key_file_sha256': cfg['key_file_sha256'],
                    'watcher_after_scope_computeds': True}

# 3) Verify the lockfile-pinned SheetJS tarball and reuse the isolated npm cache.
artifact = p / 'sheetjs.tgz'
integrity = 'sha512-' + base64.b64encode(hashlib.sha512(artifact.read_bytes()).digest()).decode()
assert integrity == cfg['integrity'], 'SheetJS tarball does not match lockfile integrity'
old_cache = pathlib.Path(cfg['old_build_dir']) / 'npm-cache'
assert old_cache.is_dir(), 'prior isolated npm cache missing'
cache = p / 'npm-cache'
if not cache.exists():
    subprocess.run(['cp', '-a', str(old_cache), str(cache)], check=True, timeout=180)
cache_entries = sum(1 for _ in cache.rglob('*'))
assert cache_entries > 1000, 'copied npm cache unexpectedly small'
result['sheetjs'] = {'lock_verified_integrity': integrity, 'tarball_bytes': artifact.stat().st_size,
                     'npm_cache_entries': cache_entries}

# 4) Build the frontend with bounded Node22 resources.
build_js = "import {build} from 'vite'; await build({css:{preprocessorMaxWorkers:0}});"
shell = ('npm cache add /deps/sheetjs.tgz --offline --cache /npm-cache && '
         'npm ci --prefer-offline --no-audit --no-fund --cache /npm-cache && '
         'node --input-type=module -e "$1"')
container_name = 'knowhub-web-ui-' + cfg['source_label'] + '-' + cfg['run_id'] + '-build'
build_cmd = ['sh', '-c', shell, 'build', build_js]
# npm needs the artifact mounted at /deps; run a variant command with the extra mount.
node = inspect_image('node:22-bookworm')
assert node['Id'] == cfg['node_image_id']
cmd = ['docker', 'run', '--rm', '--name', container_name,
       '--label', 'knowhub.task=cross-workspace-qa', '--label', 'knowhub.build=' + cfg['run_id'],
       '--memory', '5g', '--memory-swap', '5g', '--cpus', '2', '--pids-limit', '512',
       '-e', 'NODE_OPTIONS=--max-old-space-size=4096', '-e', 'VITE_IS_DOCKER=true',
       '-e', 'VITE_FRONTEND_COMMIT=' + cfg['frontend_source_sha'][:12],
       '-v', str(frontend) + ':/frontend', '-v', str(cache) + ':/npm-cache',
       '-v', str(artifact) + ':/deps/sheetjs.tgz:ro',
       '-w', '/frontend', node['Id'], *build_cmd]
build_started = time.monotonic()
with open(p / 'frontend-build.txt', 'wb') as log:
    try:
        build_rc = subprocess.run(cmd, stdout=log, stderr=subprocess.STDOUT, timeout=1800).returncode
        build_timed_out = False
    except subprocess.TimeoutExpired:
        build_rc = 124
        build_timed_out = True
        check = subprocess.run(['docker', 'inspect', container_name], capture_output=True, text=True, timeout=20)
        if check.returncode == 0:
            current = json.loads(check.stdout)[0]
            if current['Config']['Labels'].get('knowhub.build') == cfg['run_id']:
                subprocess.run(['docker', 'rm', '--force', container_name], capture_output=True, check=True, timeout=30)
result['frontend_build'] = {'exit_code': build_rc, 'timed_out': build_timed_out,
                            'elapsed_ms': round((time.monotonic() - build_started) * 1000),
                            'log': 'frontend-build.txt'}
if build_rc != 0:
    raise RuntimeError('task frontend build failed; inspect frontend-build.txt')
assert (frontend / 'dist' / 'index.html').is_file(), 'dist/index.html missing'
dist_files = [f for f in (frontend / 'dist').rglob('*') if f.is_file()]
result['frontend_build'].update({'dist_file_count': len(dist_files),
                                 'dist_bytes': sum(f.stat().st_size for f in dist_files),
                                 'index_sha256': sha_file(frontend / 'dist' / 'index.html')})

# 5) Build the uniquely tagged, task-labelled UI runtime image from the verified nginx base.
nginx = inspect_image(cfg['nginx_image'])
assert nginx['Id'] == cfg['nginx_image_id'], 'unexpected nginx base image'
context = p / 'ui'
if context.exists():
    shutil.rmtree(context)
context.mkdir(mode=0o700)
shutil.copytree(frontend / 'dist', context / 'dist')
for filename in ('nginx.conf', 'nginx-api-proxy.conf', 'nginx-http.conf', 'docker-entrypoint.sh'):
    shutil.copy2(frontend / filename, context / filename)
dockerfile = ('FROM ' + cfg['nginx_image'] + '\n'
              'LABEL knowhub.task="cross-workspace-qa" '
              'org.opencontainers.image.revision="' + cfg['frontend_source_sha'] + '" '
              'org.opencontainers.image.source="https://github.com/suoak/WeKnora" '
              'knowhub.frontend_source_sha="' + cfg['frontend_source_sha'] + '"\n'
              'COPY dist /usr/share/nginx/html\n'
              'COPY nginx.conf /etc/nginx/templates/default.conf.template\n'
              'COPY nginx-api-proxy.conf /etc/nginx/api-proxy.conf\n'
              'COPY nginx-http.conf /etc/nginx/conf.d/00-weknora-http.conf\n'
              'COPY docker-entrypoint.sh /docker-entrypoint.sh\n'
              'RUN chmod +x /docker-entrypoint.sh\n'
              'ENTRYPOINT ["/docker-entrypoint.sh"]\n')
(context / 'Dockerfile').write_text(dockerfile)
assert cfg['ui_image'] != exp['old_frontend_image'], 'new UI tag must be unique'
if subprocess.run(['docker', 'image', 'inspect', cfg['ui_image']], capture_output=True, timeout=20).returncode == 0:
    raise RuntimeError('new UI image tag already exists')
ui_started = time.monotonic()
with open(p / 'ui-image.txt', 'wb') as log:
    ui_rc = subprocess.run(['docker', 'build', '--pull=false', '--memory', '1g',
                            '--cpu-period', '100000', '--cpu-quota', '100000',
                            '--label', 'knowhub.task=cross-workspace-qa',
                            '--label', 'knowhub.build=' + cfg['run_id'],
                            '-t', cfg['ui_image'], str(context)],
                           stdout=log, stderr=subprocess.STDOUT, timeout=240).returncode
result['ui_image_build'] = {'exit_code': ui_rc, 'elapsed_ms': round((time.monotonic() - ui_started) * 1000),
                            'log': 'ui-image.txt'}
if ui_rc != 0:
    raise RuntimeError('task UI runtime image build failed; inspect ui-image.txt')
new_image = inspect_image(cfg['ui_image'])
labels = new_image['Config'].get('Labels') or {}
assert labels.get('knowhub.task') == 'cross-workspace-qa', 'new UI image task label mismatch'
assert labels.get('org.opencontainers.image.revision') == cfg['frontend_source_sha'], 'new UI image revision label mismatch'
assert new_image['Id'] != exp['old_frontend_image_id'], 'new UI image unexpectedly identical to old image'
result['ui_image_inspect'] = {'Id': new_image['Id'], 'tag': cfg['ui_image'], 'labels': {
    'knowhub.task': labels.get('knowhub.task'),
    'org.opencontainers.image.revision': labels.get('org.opencontainers.image.revision'),
    'knowhub.frontend_source_sha': labels.get('knowhub.frontend_source_sha')},
    'repotags': new_image.get('RepoTags'), 'size': new_image.get('Size')}

# 6) Bounded targeted UI tests and typecheck against the exact cd9 source.
runtime_checks = {}
if cfg.get('run_tests'):
    tests_started = time.monotonic()
    tests = run_node_container('knowhub-web-ui-' + cfg['source_label'] + '-' + cfg['run_id'] + '-tests',
                               ['./node_modules/.bin/tsx', '--test', *cfg['targeted_test_files']],
                               420, p / 'targeted-tests.txt')
    tests['elapsed_ms_total'] = round((time.monotonic() - tests_started) * 1000)
    runtime_checks['targeted_tests'] = tests
if cfg.get('run_typecheck'):
    tc_started = time.monotonic()
    tc = run_node_container('knowhub-web-ui-' + cfg['source_label'] + '-' + cfg['run_id'] + '-typecheck',
                            ['./node_modules/.bin/vue-tsc', '--build'],
                            480, p / 'typecheck.txt')
    tc['elapsed_ms_total'] = round((time.monotonic() - tc_started) * 1000)
    runtime_checks['typecheck'] = tc
result['runtime_checks'] = runtime_checks
result['status'] = 'PASS'
print(json.dumps(result))
'''

REFRESH_REMOTE = r'''
import hashlib, json, os, pathlib, shutil, socket, subprocess, time, urllib.request

assert socket.gethostname() == 'aqyfzx10' and os.geteuid() == 1000
p = pathlib.Path(__file__).resolve().parent
opts = json.loads((p / 'refresh-options.json').read_text())
cfg = opts['cfg']
exp = cfg['expected_stack']

def inspect_container(name):
    return json.loads(subprocess.check_output(['docker', 'inspect', name], text=True, timeout=20))[0]

def inspect_image(ref):
    return json.loads(subprocess.check_output(['docker', 'image', 'inspect', ref], text=True, timeout=20))[0]

def sha_file(path):
    return hashlib.sha256(pathlib.Path(path).read_bytes()).hexdigest()

def http_check(url):
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    with opener.open(url, timeout=15) as resp:
        data = resp.read(65536)
        return {'status': resp.status, 'bytes_len': len(data), 'sha256': hashlib.sha256(data).hexdigest()}

def brief(c):
    labels = c['Config'].get('Labels') or {}
    return {
        'Id': c['Id'], 'Image': c['Image'], 'ConfigImage': c['Config']['Image'],
        'Running': c['State'].get('Running'),
        'Health': (c['State'].get('Health') or {}).get('Status'),
        'Labels': {k: labels.get(k) for k in (
            'knowhub.task', 'knowhub.run_id', 'knowhub.source_sha',
            'com.docker.compose.project', 'com.docker.compose.service',
            'com.docker.compose.config-hash', 'com.docker.compose.image',
            'org.opencontainers.image.revision', 'knowhub.frontend_source_sha')},
        'Ports': c['NetworkSettings'].get('Ports'),
        'Mounts': [{'Type': m.get('Type'), 'Name': m.get('Name'), 'Source': m.get('Source'),
                    'Destination': m.get('Destination')} for m in c.get('Mounts', [])],
    }

def stack_state():
    names = ('app', 'frontend', 'postgres', 'redis', 'docreader')
    return {n: brief(inspect_container(exp['project'] + '-' + n)) for n in names}

sd = pathlib.Path(exp['stack_dir'])
assert sd == p.parent / exp['project'], 'unexpected stack dir'
compose_path = sd / 'compose.json'
assert oct(compose_path.stat().st_mode & 0o777) == '0o600', 'compose mode mismatch'
compose_before_sha = sha_file(compose_path)
assert compose_before_sha == exp['old_compose_sha256'], 'compose changed since initial verification'
manifest_path = sd / 'stack-manifest.json'
manifest_before_sha = sha_file(manifest_path)
manifest = json.loads(manifest_path.read_text())
assert manifest['project'] == exp['project']
assert manifest['source_sha'] == exp['backend_source_sha']
assert manifest['remote_dir'] == exp['stack_dir']
assert manifest['images']['app'] == exp['app_image']
assert manifest['images']['frontend'] == exp['original_manifest_frontend_image']
assert manifest_before_sha == exp['original_manifest_sha256'], 'original stack manifest hash mismatch'
assert manifest['app_loopback_port'] == exp['app_port'] and manifest['frontend_loopback_port'] == exp['frontend_port']

pre = stack_state()
for name, expected_id in (('app', exp['app_container_id']), ('frontend', exp['old_frontend_container_id']),
                          ('postgres', exp['postgres_container_id']), ('redis', exp['redis_container_id']),
                          ('docreader', exp['docreader_container_id'])):
    assert pre[name]['Running'] is True, name + ' not running'
    assert pre[name]['Id'] == expected_id, name + ' container id mismatch'
    assert pre[name]['Labels']['knowhub.task'] == 'cross-workspace-qa', name + ' task label mismatch'
    assert pre[name]['Labels']['com.docker.compose.project'] == exp['project'], name + ' project label mismatch'
    assert pre[name]['Labels']['knowhub.source_sha'] == exp['backend_source_sha'], name + ' source label mismatch'
assert pre['app']['ConfigImage'] == exp['app_image'] and pre['app']['Image'] == exp['app_image_id']
assert pre['app']['Health'] == 'healthy', 'app not healthy before refresh'
assert pre['frontend']['ConfigImage'] == exp['old_frontend_image']
assert pre['frontend']['Image'] == exp['old_frontend_image_id']
assert pre['frontend']['Labels']['org.opencontainers.image.revision'] == exp['old_frontend_revision']
assert pre['frontend']['Labels']['knowhub.frontend_source_sha'] == exp['old_frontend_revision']
assert pre['frontend']['Labels']['com.docker.compose.image'] == exp['old_frontend_image_id']
assert pre['frontend']['Mounts'] == []
assert any(e.get('HostIp') == '127.0.0.1' and int(e.get('HostPort') or 0) == exp['app_port']
           for e in (pre['app']['Ports'].get('8080/tcp') or [])), 'app port mismatch'
assert any(e.get('HostIp') == '127.0.0.1' and int(e.get('HostPort') or 0) == exp['frontend_port']
           for e in (pre['frontend']['Ports'].get('80/tcp') or [])), 'frontend port mismatch'
net_id = subprocess.check_output(['docker', 'network', 'inspect', exp['project'] + '-net', '--format', '{{.Id}}'], text=True, timeout=20).strip()
assert net_id == exp['network_id'], 'network id mismatch'
file_hashes_before = {}
for fname in ('app.env', 'postgres.env', 'config.yaml', 'redis.conf', 'root-fixture-private.json', 'stack-manifest.json'):
    file_hashes_before[fname] = sha_file(sd / fname)
health_before = http_check('http://127.0.0.1:%d/health' % exp['app_port'])
assert health_before['status'] == 200, 'app health failed before refresh'
front_before = http_check('http://127.0.0.1:%d/' % exp['frontend_port'])
assert front_before['status'] == 200, 'frontend failed before refresh'

# Verify the freshly built image matches the requested tag/id/labels.
new_image = inspect_image(cfg['ui_image'])
assert new_image['Id'] == cfg['new_frontend_image_id'], 'built UI image id changed unexpectedly'
new_labels = new_image['Config'].get('Labels') or {}
assert new_labels.get('knowhub.task') == 'cross-workspace-qa', 'new UI image task label mismatch'
assert new_labels.get('org.opencontainers.image.revision') == cfg['frontend_source_sha'], 'new UI image revision mismatch'
assert new_image['Id'] != exp['old_frontend_image_id'], 'new image equals old image'

# Mutate ONLY services.frontend.image in the task compose file.
raw_before = compose_path.read_text()
assert raw_before.count(exp['old_frontend_image']) == 1, 'expected exactly one old frontend image reference in compose'
compose_obj = json.loads(raw_before)
before_copy = json.loads(raw_before)
compose_obj['services']['frontend']['image'] = cfg['ui_image']
# Prove the only semantic difference is the frontend image field.
def diff_paths(a, b, prefix=''):
    out = []
    if type(a) is not type(b):
        return [prefix]
    if isinstance(a, dict):
        for key in sorted(set(a) | set(b)):
            path = prefix + '/' + key
            if key not in a or key not in b:
                out.append(path)
            else:
                out.extend(diff_paths(a[key], b[key], path))
    elif isinstance(a, list):
        if a != b:
            out.append(prefix)
    elif a != b:
        out.append(prefix)
    return out
changed = diff_paths(before_copy, compose_obj)
assert changed == ['/services/frontend/image'], 'unexpected compose semantic diff: ' + repr(changed)
new_raw = json.dumps(compose_obj, indent=2) + '\n'
tmp_path = sd / ('compose.json.tmp-' + cfg['run_id'])
with open(tmp_path, 'w') as fh:
    fh.write(new_raw)
os.chmod(tmp_path, 0o600)
assert sha_file(compose_path) == compose_before_sha, 'compose changed concurrently'
os.replace(tmp_path, compose_path)
compose_after_sha = sha_file(compose_path)
assert oct(compose_path.stat().st_mode & 0o777) == '0o600'
after_copy = json.loads(compose_path.read_text())
assert diff_paths(before_copy, after_copy) == ['/services/frontend/image']

# Recreate ONLY the task frontend service.
started = time.monotonic()
proc = subprocess.run(['docker', 'compose', '-p', exp['project'], '-f', str(compose_path),
                       'up', '-d', '--no-deps', 'frontend'],
                      cwd=str(sd), capture_output=True, text=True, timeout=240)
compose_up = {'exit_code': proc.returncode,
              'stdout_excerpt': (proc.stdout or '')[-1500:],
              'stderr_excerpt': (proc.stderr or '')[-1500:],
              'elapsed_ms': round((time.monotonic() - started) * 1000)}
if proc.returncode != 0:
    raise RuntimeError('docker compose up frontend failed: ' + (proc.stderr or proc.stdout)[-1200:])

# Wait for the recreated frontend to be running and serving HTTP.
deadline = time.monotonic() + 60
post = None
front_after = None
while time.monotonic() < deadline:
    post = stack_state()
    if post['frontend']['Id'] != exp['old_frontend_container_id'] and post['frontend']['Running']:
        try:
            front_after = http_check('http://127.0.0.1:%d/' % exp['frontend_port'])
            if front_after['status'] == 200:
                break
        except Exception:
            pass
    time.sleep(1)
assert post is not None and front_after is not None and front_after['status'] == 200, 'refreshed frontend did not become ready'

# Post-mutation verification: only frontend changed; backend/DB/net/config files preserved.
assert post['frontend']['Id'] != pre['frontend']['Id'], 'frontend container was not recreated'
assert post['frontend']['ConfigImage'] == cfg['ui_image'], 'frontend container image mismatch'
assert post['frontend']['Image'] == cfg['new_frontend_image_id'], 'frontend container image id mismatch'
assert post['frontend']['Running'] is True
assert post['frontend']['Labels']['knowhub.task'] == 'cross-workspace-qa'
assert post['frontend']['Labels']['com.docker.compose.project'] == exp['project']
assert post['frontend']['Labels']['com.docker.compose.service'] == 'frontend'
assert post['frontend']['Labels']['knowhub.source_sha'] == exp['backend_source_sha']
assert post['frontend']['Labels']['org.opencontainers.image.revision'] == cfg['frontend_source_sha']
assert post['frontend']['Mounts'] == []
assert any(e.get('HostIp') == '127.0.0.1' and int(e.get('HostPort') or 0) == exp['frontend_port']
           for e in (post['frontend']['Ports'].get('80/tcp') or [])), 'refreshed frontend port mismatch'
for name in ('app', 'postgres', 'redis', 'docreader'):
    assert post[name]['Id'] == pre[name]['Id'], name + ' container changed'
    assert post[name]['Image'] == pre[name]['Image'], name + ' image changed'
    assert post[name]['Running'] is True
assert post['app']['ConfigImage'] == exp['app_image']
assert post['app']['Health'] == 'healthy', 'app health regressed after frontend refresh'
assert post['app']['Labels']['com.docker.compose.config-hash'] == pre['app']['Labels']['com.docker.compose.config-hash']
assert post['app']['Labels']['com.docker.compose.image'] == pre['app']['Labels']['com.docker.compose.image']
health_after = http_check('http://127.0.0.1:%d/health' % exp['app_port'])
assert health_after['status'] == 200
assert health_after['sha256'] == health_before['sha256']
net_after = subprocess.check_output(['docker', 'network', 'inspect', exp['project'] + '-net', '--format', '{{.Id}}'], text=True, timeout=20).strip()
assert net_after == net_id
file_hashes_after = {}
for fname in ('app.env', 'postgres.env', 'config.yaml', 'redis.conf', 'root-fixture-private.json', 'stack-manifest.json'):
    file_hashes_after[fname] = sha_file(sd / fname)
assert file_hashes_after == file_hashes_before, 'stack config/key/manifest files changed unexpectedly'
assert sha_file(manifest_path) == manifest_before_sha, 'original stack manifest was modified'

result = {
    'status': 'PASS',
    'run_id': cfg['run_id'],
    'compose_before_sha256': compose_before_sha,
    'compose_after_sha256': compose_after_sha,
    'compose_semantic_diff': changed,
    'compose_up': compose_up,
    'pre': {'containers': pre, 'file_sha256': file_hashes_before, 'manifest_sha256': manifest_before_sha,
            'network_id': net_id, 'app_health': health_before, 'frontend_root': front_before},
    'post': {'containers': post, 'file_sha256': file_hashes_after, 'manifest_sha256': manifest_before_sha,
             'network_id': net_after, 'app_health': health_after, 'frontend_root': front_after},
    'new_frontend_image': cfg['ui_image'],
    'new_frontend_image_id': cfg['new_frontend_image_id'],
    'frontend_source_sha': cfg['frontend_source_sha'],
    'backend_source_sha': cfg['backend_source_sha'],
    'original_manifest': manifest,
}
print(json.dumps(result))
'''


def sha256_file(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


def run_remote_script(client, remote_script: str, timeout: int) -> tuple[int, str, str]:
    """Run a remote Python script, draining stdout/stderr concurrently."""
    import time

    _, out, err = client.exec_command(
        "python3 -u " + shlex.quote(remote_script), timeout=timeout
    )
    channel = out.channel
    stdout_parts: list[bytes] = []
    stderr_parts: list[bytes] = []
    deadline = time.monotonic() + timeout
    while True:
        if channel.recv_ready():
            stdout_parts.append(channel.recv(65536))
        if channel.recv_stderr_ready():
            stderr_parts.append(channel.recv_stderr(65536))
        if channel.exit_status_ready():
            while channel.recv_ready():
                stdout_parts.append(channel.recv(65536))
            while channel.recv_stderr_ready():
                stderr_parts.append(channel.recv_stderr(65536))
            break
        if time.monotonic() > deadline:
            channel.close()
            raise TimeoutError("remote refresh operation exceeded timeout")
        time.sleep(0.05)
    code = channel.recv_exit_status()
    return (
        code,
        b"".join(stdout_parts).decode("utf-8", "replace"),
        b"".join(stderr_parts).decode("utf-8", "replace"),
    )


def load_baseline_manifest(path: Path) -> tuple[Path, str, dict]:
    if not path.is_file():
        raise FileNotFoundError(str(path))
    digest = sha256_file(path)
    if digest != BASELINE_REFRESHED_MANIFEST_SHA256:
        raise ValueError("Baseline refreshed manifest sha256 mismatch: " + digest)
    manifest = json.loads(path.read_text(encoding="utf-8"))
    expected = {
        "project": PROJECT,
        "source_sha": BACKEND_SOURCE_SHA,
        "backend_source_sha": BACKEND_SOURCE_SHA,
        "remote_dir": STACK_DIR,
        "app_loopback_port": APP_PORT,
        "frontend_loopback_port": FRONTEND_PORT,
        "frontend_source_sha": OLD_FRONTEND_REVISION,
        "frontend_image_revision": OLD_FRONTEND_REVISION,
        "frontend_image_id": OLD_FRONTEND_IMAGE_ID,
        "app_image_id": APP_IMAGE_ID,
        "backend_image_id": APP_IMAGE_ID,
        "app_container_id": APP_CONTAINER_ID,
        "original_stack_manifest_sha256": ORIGINAL_MANIFEST_SHA256,
        "compose_sha256_after": OLD_COMPOSE_SHA256,
        "refreshed_manifest_path_unused": None,
    }
    expected.pop("refreshed_manifest_path_unused")
    for key, value in expected.items():
        if manifest.get(key) != value:
            raise ValueError(f"Baseline refreshed manifest field {key} mismatch")
    if manifest.get("images", {}).get("app") != APP_IMAGE:
        raise ValueError("Baseline refreshed manifest app image mismatch")
    if manifest.get("images", {}).get("frontend") != OLD_FRONTEND_IMAGE:
        raise ValueError("Baseline refreshed manifest frontend image mismatch")
    return path, digest, manifest


def finalize_refresh_receipt(
    *,
    receipt: dict,
    refresh_result: dict,
    build_result: dict,
    baseline_path: Path,
    baseline_sha: str,
    out_dir: Path,
    source_sha: str,
    ui_image: str,
    new_image_id: str,
) -> None:
    """Validate the completed frontend-only refresh and write final receipts.

    Reads compose_sha256 from restore data where available; the remote refresh
    script reports compose_before_sha256/compose_after_sha256 at top level and
    pre/post state without a nested compose hash.
    """
    original_remote_manifest = refresh_result["original_manifest"]
    if original_remote_manifest.get("project") != PROJECT or original_remote_manifest.get("source_sha") != BACKEND_SOURCE_SHA:
        raise ValueError("Remote original stack manifest identity mismatch")
    if original_remote_manifest.get("images", {}).get("app") != APP_IMAGE:
        raise ValueError("Remote original stack manifest app image mismatch")
    if original_remote_manifest.get("images", {}).get("frontend") != ORIGINAL_MANIFEST_FRONTEND_IMAGE:
        raise ValueError("Remote original stack manifest frontend image was modified")
    if refresh_result["post"]["manifest_sha256"] != refresh_result["pre"]["manifest_sha256"]:
        raise ValueError("Remote original stack manifest changed during refresh")
    if refresh_result["pre"]["manifest_sha256"] != ORIGINAL_MANIFEST_SHA256:
        raise ValueError("Remote original stack manifest sha256 mismatch")
    if sha256_file(baseline_path) != baseline_sha:
        raise ValueError("Baseline refreshed manifest changed unexpectedly")
    if refresh_result.get("compose_before_sha256") != OLD_COMPOSE_SHA256:
        raise ValueError("Baseline compose sha256 mismatch")

    refreshed_manifest = dict(original_remote_manifest)
    refreshed_manifest["images"] = dict(original_remote_manifest["images"])
    refreshed_manifest["images"]["frontend"] = ui_image
    refreshed_manifest.update(
        {
            "backend_source_sha": BACKEND_SOURCE_SHA,
            "source_sha": BACKEND_SOURCE_SHA,
            "frontend_source_sha": source_sha,
            "app_image_id": APP_IMAGE_ID,
            "backend_image_id": APP_IMAGE_ID,
            "app_container_id": refresh_result["post"]["containers"]["app"]["Id"],
            "frontend_image_id": new_image_id,
            "frontend_image_revision": source_sha,
            "previous_frontend_image": OLD_FRONTEND_IMAGE,
            "previous_frontend_image_id": OLD_FRONTEND_IMAGE_ID,
            "previous_frontend_source_sha": OLD_FRONTEND_REVISION,
            "baseline_refreshed_manifest_sha256": baseline_sha,
            "refreshed_at_utc": utc_now_iso(),
            "ui_refresh_run_id": receipt.get("run_id"),
            "ui_refresh_receipt": "refresh-result.json",
            "original_stack_manifest_sha256": refresh_result["pre"]["manifest_sha256"],
            "compose_sha256_before": refresh_result["compose_before_sha256"],
            "compose_sha256_after": refresh_result["compose_after_sha256"],
            "compose_frontend_refresh_only": True,
            "backend_containers_unchanged": True,
        }
    )
    (out_dir / "refreshed-stack-manifest.json").write_text(
        json.dumps(refreshed_manifest, indent=2) + "\n", encoding="utf-8"
    )

    runtime_checks = build_result.get("runtime_checks") or {}
    tests_info = runtime_checks.get("targeted_tests") or {}
    tc_info = runtime_checks.get("typecheck") or {}
    receipt.update(
        {
            "status": "PASS",
            "refreshed_manifest_summary": {
                "path": "refreshed-stack-manifest.json",
                "project": refreshed_manifest.get("project"),
                "source_sha": refreshed_manifest.get("source_sha"),
                "frontend_source_sha": refreshed_manifest.get("frontend_source_sha"),
                "frontend_image": refreshed_manifest["images"]["frontend"],
                "frontend_image_id": refreshed_manifest.get("frontend_image_id"),
            },
            "targeted_tests": {
                "ran": bool(tests_info),
                "exit_code": tests_info.get("exit_code"),
                "timed_out": tests_info.get("timed_out"),
                "elapsed_ms": tests_info.get("elapsed_ms"),
                "log": "targeted-tests.txt" if tests_info else None,
                "status": (
                    "NOT_RUN"
                    if not tests_info
                    else "PASS"
                    if tests_info.get("exit_code") == 0
                    else "TIMEOUT"
                    if tests_info.get("timed_out")
                    else "FAIL"
                ),
            },
            "typecheck": {
                "ran": bool(tc_info),
                "exit_code": tc_info.get("exit_code"),
                "timed_out": tc_info.get("timed_out"),
                "elapsed_ms": tc_info.get("elapsed_ms"),
                "log": "typecheck.txt" if tc_info else None,
                "status": (
                    "NOT_RUN"
                    if not tc_info
                    else "PASS"
                    if tc_info.get("exit_code") == 0
                    else "TIMEOUT"
                    if tc_info.get("timed_out")
                    else "FAIL"
                ),
            },
            "stack_preserved": {
                "backend_container_ids_unchanged": (
                    refresh_result["pre"]["containers"]["app"]["Id"]
                    == refresh_result["post"]["containers"]["app"]["Id"]
                    and refresh_result["pre"]["containers"]["postgres"]["Id"]
                    == refresh_result["post"]["containers"]["postgres"]["Id"]
                    and refresh_result["pre"]["containers"]["redis"]["Id"]
                    == refresh_result["post"]["containers"]["redis"]["Id"]
                    and refresh_result["pre"]["containers"]["docreader"]["Id"]
                    == refresh_result["post"]["containers"]["docreader"]["Id"]
                ),
                "stack_config_key_file_sha256_unchanged": (
                    refresh_result["pre"]["file_sha256"] == refresh_result["post"]["file_sha256"]
                ),
                "original_stack_manifest_unchanged": (
                    refresh_result["pre"]["manifest_sha256"] == refresh_result["post"]["manifest_sha256"]
                ),
                "network_id_unchanged": (
                    refresh_result["pre"]["network_id"] == refresh_result["post"]["network_id"]
                ),
                "app_health_unchanged": (
                    refresh_result["pre"]["app_health"]["sha256"]
                    == refresh_result["post"]["app_health"]["sha256"]
                ),
                "compose_changed_fields": refresh_result["compose_semantic_diff"],
            },
        }
    )
    receipt.pop("error", None)


def verify_and_finalize_existing_receipt(out_dir: Path, source_sha: str) -> int:
    """Finalize a refresh whose remote build+frontend swap already completed.

    Used only when the local finalization failed after a successful remote
    refresh. Re-verifies the live isolated stack container ids, labels, image,
    compose hash, config file hashes, and health against the recorded remote
    post-state before writing the refreshed manifest and PASS receipt.
    """
    receipt_path = out_dir / "refresh-result.json"
    receipt = json.loads(receipt_path.read_text(encoding="utf-8"))
    if receipt.get("schema_version") != "cross-workspace-ui-refresh.v2":
        raise ValueError("Unexpected receipt schema")
    if receipt.get("frontend_source_sha") != source_sha:
        raise ValueError("Existing receipt frontend source mismatch")
    build_result = receipt.get("build") or {}
    refresh_result = receipt.get("refresh") or {}
    if build_result.get("status") != "PASS" or refresh_result.get("status") != "PASS":
        raise ValueError("Existing receipt does not have PASS build and refresh phases")
    if build_result.get("run_id") != refresh_result.get("run_id") or build_result.get("run_id") != receipt.get("run_id"):
        raise ValueError("Existing receipt run id mismatch")
    if build_result.get("frontend_source_sha") != source_sha:
        raise ValueError("Existing build receipt frontend source mismatch")
    new_image_id = build_result.get("ui_image_inspect", {}).get("Id")
    if new_image_id != receipt.get("new_frontend_image_id"):
        raise ValueError("Existing build receipt image id mismatch")
    baseline_path = REPO_ROOT / BASELINE_REFRESHED_MANIFEST_REL
    baseline_path, baseline_sha, _ = load_baseline_manifest(baseline_path)
    if sha256_file(baseline_path) != baseline_sha:
        raise ValueError("Baseline refreshed manifest changed unexpectedly")

    post = refresh_result["post"]
    expected = post["containers"]
    expected_files = post["file_sha256"]
    expected_manifest_sha = post["manifest_sha256"]
    expected_network = post["network_id"]
    expected_frontend_image_id = refresh_result["new_frontend_image_id"]
    expected_frontend_image = refresh_result["new_frontend_image"]

    remote_code = REMOTE_HOST_ASSERT + f"""
import hashlib, json, pathlib, socket, subprocess, urllib.request
project = {PROJECT!r}
def inspect(name):
    return json.loads(subprocess.check_output(['docker', 'inspect', name], text=True, timeout=20))[0]
def brief(c):
    labels = c['Config'].get('Labels') or {{}}
    return {{'Id': c['Id'], 'Image': c['Image'], 'ConfigImage': c['Config']['Image'],
            'Running': c['State'].get('Running'), 'Health': (c['State'].get('Health') or {{}}).get('Status'),
            'Labels': {{k: labels.get(k) for k in ('knowhub.task', 'knowhub.run_id', 'knowhub.source_sha',
                'com.docker.compose.project', 'com.docker.compose.service', 'com.docker.compose.config-hash',
                'com.docker.compose.image', 'org.opencontainers.image.revision', 'knowhub.frontend_source_sha')}},
            'Ports': c['NetworkSettings'].get('Ports'),
            'Mounts': [{{'Type': m.get('Type'), 'Name': m.get('Name'), 'Source': m.get('Source'),
                         'Destination': m.get('Destination')}} for m in c.get('Mounts', [])]}}
state = {{n: brief(inspect(project + '-' + n)) for n in ('app', 'frontend', 'postgres', 'redis', 'docreader')}}
sd = pathlib.Path({STACK_DIR!r})
files = {{}}
for fname in ('app.env', 'postgres.env', 'config.yaml', 'redis.conf', 'root-fixture-private.json', 'stack-manifest.json'):
    files[fname] = hashlib.sha256((sd / fname).read_bytes()).hexdigest()
compose_sha = hashlib.sha256((sd / 'compose.json').read_bytes()).hexdigest()
network_id = subprocess.check_output(['docker', 'network', 'inspect', project + '-net', '--format', '{{{{.Id}}}}'], text=True, timeout=20).strip()
def http_check(url):
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({{}}))
    with opener.open(url, timeout=15) as resp:
        data = resp.read(65536)
        return {{'status': resp.status, 'bytes_len': len(data), 'sha256': hashlib.sha256(data).hexdigest()}}
print(json.dumps({{'containers': state, 'files': files, 'compose_sha256': compose_sha,
    'network_id': network_id, 'manifest_sha256': files['stack-manifest.json'],
    'frontend_root': http_check('http://127.0.0.1:{FRONTEND_PORT}/'),
    'app_health': http_check('http://127.0.0.1:{APP_PORT}/health')}}))
"""
    with connect() as client:
        _, out, err = client.exec_command("python3 -u -c " + shlex.quote(remote_code), timeout=60)
        raw = out.read()
        err_raw = err.read()
        if out.channel.recv_exit_status() != 0:
            raise RuntimeError("Live stack verification failed: " + redact_text(err_raw.decode("utf-8", "replace")[-800:]))
        live = json.loads(raw)
    if live["compose_sha256"] != refresh_result["compose_after_sha256"]:
        raise ValueError("Live compose sha256 differs from refresh post-state")
    if live["files"] != expected_files:
        raise ValueError("Live stack files differ from refresh post-state")
    if live["manifest_sha256"] != expected_manifest_sha or live["manifest_sha256"] != ORIGINAL_MANIFEST_SHA256:
        raise ValueError("Live original stack manifest sha mismatch")
    if live["network_id"] != expected_network:
        raise ValueError("Live network id differs from refresh post-state")
    if live["frontend_root"]["sha256"] != post["frontend_root"]["sha256"]:
        raise ValueError("Live frontend root differs from refresh post-state")
    if live["app_health"]["sha256"] != post["app_health"]["sha256"]:
        raise ValueError("Live app health differs from refresh post-state")
    for name in ("app", "postgres", "redis", "docreader"):
        if live["containers"][name]["Id"] != expected[name]["Id"]:
            raise ValueError(name + " container changed after refresh")
    fe = live["containers"]["frontend"]
    if fe["Id"] != expected["frontend"]["Id"] or fe["Image"] != expected_frontend_image_id:
        raise ValueError("Live frontend differs from refresh post-state")
    if fe["ConfigImage"] != expected_frontend_image or fe["Labels"]["org.opencontainers.image.revision"] != source_sha:
        raise ValueError("Live frontend image/revision mismatch")
    if fe["Labels"]["knowhub.task"] != "cross-workspace-qa" or fe["Labels"]["com.docker.compose.service"] != "frontend":
        raise ValueError("Live frontend labels mismatch")
    if not fe["Running"]:
        raise ValueError("Live frontend is not running")

    finalize_refresh_receipt(
        receipt=receipt,
        refresh_result=refresh_result,
        build_result=build_result,
        baseline_path=baseline_path,
        baseline_sha=baseline_sha,
        out_dir=out_dir,
        source_sha=source_sha,
        ui_image=expected_frontend_image,
        new_image_id=expected_frontend_image_id,
    )
    receipt["finalization_mode"] = "verified-existing-post-refresh-state"
    receipt["finished_at_utc"] = utc_now_iso()
    receipt_path.write_text(json.dumps(receipt, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
    print(json.dumps({
        "status": receipt["status"],
        "run_id": receipt.get("run_id"),
        "new_frontend_image": receipt.get("new_frontend_image"),
        "new_frontend_image_id": receipt.get("new_frontend_image_id"),
        "targeted_tests": receipt.get("targeted_tests"),
        "typecheck": receipt.get("typecheck"),
        "refresh_receipt": str(receipt_path),
        "finalization_mode": receipt["finalization_mode"],
        "error": receipt.get("error"),
    }))
    return 0 if receipt["status"] == "PASS" else 1


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--source-ref", default=DEFAULT_FRONTEND_REF)
    parser.add_argument(
        "--baseline-manifest",
        type=Path,
        default=REPO_ROOT / BASELINE_REFRESHED_MANIFEST_REL,
    )
    parser.add_argument(
        "--output-dir",
        type=Path,
        default=REPO_ROOT / "docs/qa/cross-workspace/live-acceptance/ui-manual-preview",
    )
    parser.add_argument("--skip-tests", action="store_true")
    parser.add_argument("--finalize-existing-receipt", action="store_true",
                        help="Verify the live stack against an already-completed remote refresh and write the final receipts")
    parser.add_argument("--skip-typecheck", action="store_true")
    args = parser.parse_args()

    repo_root = REPO_ROOT
    source_sha = subprocess.check_output(
        ["git", "rev-parse", "--verify", args.source_ref + "^{commit}"], cwd=repo_root, text=True
    ).strip()
    if source_sha not in ALLOWED_FRONTEND_REFS:
        raise ValueError(
            "Expected exact allowlisted frontend source commit; got "
            + source_sha
            + " from "
            + str(args.source_ref)
        )
    source_label = ALLOWED_FRONTEND_REFS[source_sha]
    out_dir: Path = args.output_dir
    if args.finalize_existing_receipt:
        return verify_and_finalize_existing_receipt(out_dir, source_sha)
    baseline_path, baseline_sha, baseline_manifest = load_baseline_manifest(args.baseline_manifest)
    if out_dir.resolve() in {
        REPO_ROOT / "docs/qa/cross-workspace/live-acceptance/ui-refresh",
        REPO_ROOT / "docs/qa/cross-workspace/live-acceptance/ui-source-preview-fix",
    }:
        raise ValueError("Refusing to overwrite prior UI evidence directory")
    out_dir.mkdir(parents=True, exist_ok=True)

    run_id = uuid.uuid4().hex[:12]
    remote_dir = REMOTE_BUILDS_ROOT + "/knowhub-web-ui-" + source_label + "-" + run_id
    ui_image = "knowhub-cross-space-ui:" + source_label + "-" + run_id
    started_at = utc_now_iso()

    receipt: dict = {
        "schema_version": "cross-workspace-ui-refresh.v2",
        "status": "FAIL",
        "started_at_utc": started_at,
        "run_id": run_id,
        "backend_source_sha": BACKEND_SOURCE_SHA,
        "frontend_source_sha": source_sha,
        "source_ref_requested": args.source_ref,
        "source_label": source_label,
        "remote_directory": remote_dir,
        "new_frontend_image": ui_image,
        "previous_frontend_image": OLD_FRONTEND_IMAGE,
        "previous_frontend_image_id": OLD_FRONTEND_IMAGE_ID,
        "previous_frontend_revision": OLD_FRONTEND_REVISION,
        "previous_frontend_container_id": OLD_FRONTEND_CONTAINER_ID,
        "previous_compose_sha256": OLD_COMPOSE_SHA256,
        "project": PROJECT,
        "baseline_manifest": {
            "local_path": str(baseline_path),
            "local_sha256": baseline_sha,
            "overwritten": False,
            "frontend_image": OLD_FRONTEND_IMAGE,
            "frontend_image_id": OLD_FRONTEND_IMAGE_ID,
            "frontend_source_sha": OLD_FRONTEND_REVISION,
        },
        "original_manifest": {
            "local_path": None,
            "local_sha256": None,
            "remote_sha256": ORIGINAL_MANIFEST_SHA256,
            "overwritten": False,
            "frontend_image": ORIGINAL_MANIFEST_FRONTEND_IMAGE,
        },
        "refreshed_manifest_path": "refreshed-stack-manifest.json",
        "acceptance_only": True,
        "production_release_build": False,
        "secret_material_read_or_written": False,
    }

    try:
        # Build exact frontend archive locally and compute per-file SHA-256.
        with tempfile.TemporaryDirectory(prefix="knowhub-ui-refresh-") as temporary:
            temp_dir = Path(temporary)
            archive_path = temp_dir / "source.tar.gz"
            source_hashes: dict[str, str] = {}
            # Disable Windows core.autocrlf for this archive so exact repository
            # LF bytes (matching the lockfile and Linux build) are packaged.
            git = subprocess.Popen(
                ["git", "-c", "core.autocrlf=false", "archive", source_sha, "--", "frontend"],
                cwd=repo_root,
                stdout=subprocess.PIPE,
            )
            with tarfile.open(fileobj=git.stdout, mode="r|") as original, tarfile.open(archive_path, "w:gz") as packed:
                for entry in original:
                    if entry.isdir():
                        continue
                    if not entry.isfile():
                        raise ValueError("Unexpected non-regular entry in git archive: " + entry.name)
                    name = entry.name
                    if (
                        not name.startswith("frontend/")
                        or name.startswith("/")
                        or ".." in Path(name).parts
                    ):
                        raise ValueError("Unsafe path in git archive: " + name)
                    if Path(name).name.startswith(".env"):
                        raise ValueError("Refusing to package environment file: " + name)
                    data = original.extractfile(entry).read()
                    source_hashes[name] = hashlib.sha256(data).hexdigest()
                    packed.addfile(entry, io.BytesIO(data))
            # Drain any tar end-of-archive padding after tarfile has read all
            # members; otherwise git archive can block on a full stdout pipe
            # while we wait for its exit status.
            while git.stdout.read(1 << 16):
                pass
            if git.wait() != 0:
                raise RuntimeError("git archive failed")
            archive_sha = sha256_file(archive_path)
            for key_name, expected_hash in KEY_FILE_SHA256.items():
                if source_hashes.get(key_name) != expected_hash:
                    raise ValueError(f"Key file hash mismatch in cd9 archive: {key_name}")
            input_field_conf = next(iter([k for k in source_hashes if k.endswith("src/components/Input-field.vue")]), None)
            # Confirm watcher ordering in the exact archived source content via local temp extraction.
            with tarfile.open(archive_path) as check_tar:
                input_member = check_tar.extractfile("frontend/src/components/Input-field.vue").read().decode("utf-8")
            watcher_marker = "watch([selectedAgentId, () => settingsStore.selectedAgentSourceTenantId], async"
            if (
                watcher_marker not in input_member
                or input_member.count(watcher_marker) != 1
                or not (
                    input_member.index("const isExcludedLegacyScope = computed")
                    < input_member.index(watcher_marker)
                    and input_member.index("const webScopeValidation = computed")
                    < input_member.index(watcher_marker)
                )
            ):
                raise ValueError("cd9 Input-field watcher is not after scope computeds")
            receipt["source_archive"] = {
                "archive_sha256": archive_sha,
                "file_count": len(source_hashes),
                "key_file_sha256": KEY_FILE_SHA256,
                "watcher_after_scope_computeds": True,
            }

            # Load the lockfile-pinned SheetJS tarball from the local npm content cache.
            lock = json.loads(
                subprocess.check_output(
                    ["git", "show", source_sha + ":frontend/package-lock.json"], cwd=repo_root, text=True
                )
            )
            entry = lock["packages"]["node_modules/xlsx"]
            if entry["resolved"] != "https://cdn.sheetjs.com/xlsx-0.20.2/xlsx-0.20.2.tgz":
                raise ValueError("Unexpected SheetJS dependency route")
            integrity = entry["integrity"]
            digest = base64.b64decode(integrity.split("-", 1)[1]).hex()
            artifact = Path(os.environ["LOCALAPPDATA"]) / "npm-cache/_cacache/content-v2/sha512" / digest[:2] / digest[2:4] / digest[4:]
            if not artifact.is_file() or hashlib.sha512(artifact.read_bytes()).hexdigest() != digest:
                raise ValueError("Cached SheetJS tarball does not match lockfile integrity")

            cfg = {
                "run_id": run_id,
                "source_ref": args.source_ref,
                "source_label": source_label,
                "frontend_source_sha": source_sha,
                "backend_source_sha": BACKEND_SOURCE_SHA,
                "directory": remote_dir,
                "ui_image": ui_image,
                "ui_revision": source_sha,
                "archive_sha256": archive_sha,
                "source_sha256": source_hashes,
                "file_count": len(source_hashes),
                "key_file_sha256": KEY_FILE_SHA256,
                "lock_sha256": KEY_FILE_SHA256["frontend/package-lock.json"],
                "input_field_sha256": KEY_FILE_SHA256["frontend/src/components/Input-field.vue"],
                "integrity": integrity,
                "node_image": "node:22-bookworm",
                "node_image_id": NODE_IMAGE_ID,
                "nginx_image": NGINX_IMAGE,
                "nginx_image_id": NGINX_IMAGE_ID,
                "old_build_dir": OLD_BUILD_DIR,
                "targeted_test_files": TARGETED_TEST_FILES,
                "run_tests": not args.skip_tests,
                "run_typecheck": not args.skip_typecheck,
                "new_frontend_image_id": None,
                "expected_stack": {
                    "project": PROJECT,
                    "stack_dir": STACK_DIR,
                    "backend_source_sha": BACKEND_SOURCE_SHA,
                    "old_frontend_image": OLD_FRONTEND_IMAGE,
                    "old_frontend_image_id": OLD_FRONTEND_IMAGE_ID,
                    "old_frontend_revision": OLD_FRONTEND_REVISION,
                    "old_frontend_container_id": OLD_FRONTEND_CONTAINER_ID,
                    "old_compose_sha256": OLD_COMPOSE_SHA256,
                    "original_manifest_frontend_image": ORIGINAL_MANIFEST_FRONTEND_IMAGE,
                    "original_manifest_sha256": ORIGINAL_MANIFEST_SHA256,
                    "app_image": APP_IMAGE,
                    "app_image_id": APP_IMAGE_ID,
                    "app_container_id": APP_CONTAINER_ID,
                    "postgres_container_id": POSTGRES_CONTAINER_ID,
                    "redis_container_id": REDIS_CONTAINER_ID,
                    "docreader_container_id": DOCREADER_CONTAINER_ID,
                    "network_id": NETWORK_ID,
                    "app_port": APP_PORT,
                    "frontend_port": FRONTEND_PORT,
                },
            }

            with connect() as client:
                setup = (
                    "import os, pathlib, socket\n"
                    "assert socket.gethostname() == 'aqyfzx10' and os.geteuid() == 1000\n"
                    "p = pathlib.Path(" + repr(remote_dir) + ")\n"
                    "assert p.parent == pathlib.Path('/mnt/sata0/knowhub-feishu-v2-builds')\n"
                    "assert not p.exists(), 'remote build directory already exists'\n"
                    "p.mkdir(mode=0o700)\n"
                )
                _, out, err = client.exec_command("python3 -c " + shlex.quote(setup), timeout=30)
                out.read()
                if out.channel.recv_exit_status() != 0:
                    raise RuntimeError("Remote build directory setup failed: " + err.read().decode("utf-8", "replace")[-600:])
                with client.open_sftp() as sftp:
                    sftp.put(str(archive_path), remote_dir + "/source.tar.gz")
                    sftp.put(str(artifact), remote_dir + "/sheetjs.tgz")
                    with sftp.file(remote_dir + "/refresh-options.json", "w") as opt_file:
                        opt_file.write(json.dumps({"cfg": cfg}))
                    with sftp.file(remote_dir + "/build.py", "w") as script_file:
                        script_file.write(BUILD_REMOTE)
                    with sftp.file(remote_dir + "/refresh_stack.py", "w") as script_file:
                        script_file.write(REFRESH_REMOTE)
                print("Uploaded verified cd9 frontend archive; building bounded task UI image.", flush=True)
                build_code, build_out, build_err = run_remote_script(client, remote_dir + "/build.py", timeout=3600)
                for log_name in ("frontend-build.txt", "ui-image.txt", "targeted-tests.txt", "typecheck.txt"):
                    try:
                        with client.open_sftp() as sftp:
                            sftp.get(remote_dir + "/" + log_name, str(out_dir / log_name))
                    except FileNotFoundError:
                        pass
                if build_code != 0:
                    raise RuntimeError(
                        "Remote UI build failed (exit %d): %s"
                        % (build_code, redact_text(build_err[-1800:]))
                    )
                build_result = json.loads([line for line in build_out.splitlines() if line.strip()][-1])
                if build_result.get("status") != "PASS":
                    raise RuntimeError("Remote UI build did not report PASS")
                new_image_id = build_result["ui_image_inspect"]["Id"]
                receipt["build"] = build_result
                receipt["new_frontend_image_id"] = new_image_id

                # Phase 2: verify again and refresh ONLY the frontend service.
                cfg["new_frontend_image_id"] = new_image_id
                options_json = json.dumps({"cfg": cfg})
                with client.open_sftp() as sftp:
                    with sftp.file(remote_dir + "/refresh-options.json", "w") as opt_file:
                        opt_file.write(options_json)
                refresh_code, refresh_out, refresh_err = run_remote_script(
                    client, remote_dir + "/refresh_stack.py", timeout=420
                )
                if refresh_code != 0:
                    raise RuntimeError(
                        "Remote frontend refresh failed (exit %d): %s"
                        % (refresh_code, redact_text(refresh_err[-1800:]))
                    )
                refresh_result = json.loads([line for line in refresh_out.splitlines() if line.strip()][-1])
                if refresh_result.get("status") != "PASS":
                    raise RuntimeError("Remote frontend refresh did not report PASS")
                receipt["refresh"] = refresh_result

        finalize_refresh_receipt(
            receipt=receipt,
            refresh_result=refresh_result,
            build_result=build_result,
            baseline_path=baseline_path,
            baseline_sha=baseline_sha,
            out_dir=out_dir,
            source_sha=source_sha,
            ui_image=ui_image,
            new_image_id=new_image_id,
        )
    except Exception as exc:  # noqa: BLE001
        receipt["status"] = "FAIL"
        receipt["error"] = redact_text(str(exc))[:2000]
    receipt["finished_at_utc"] = utc_now_iso()
    (out_dir / "refresh-result.json").write_text(
        json.dumps(receipt, indent=2, ensure_ascii=False) + "\n", encoding="utf-8"
    )
    print(
        json.dumps(
            {
                "status": receipt["status"],
                "run_id": run_id,
                "new_frontend_image": receipt.get("new_frontend_image"),
                "new_frontend_image_id": receipt.get("new_frontend_image_id"),
                "targeted_tests": receipt.get("targeted_tests"),
                "typecheck": receipt.get("typecheck"),
                "refresh_receipt": str(out_dir / "refresh-result.json"),
                "error": receipt.get("error"),
            }
        )
    )
    return 0 if receipt["status"] == "PASS" else 1


if __name__ == "__main__":
    raise SystemExit(main())
