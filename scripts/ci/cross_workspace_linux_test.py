"""Run an exact source snapshot in the existing isolated Linux build image.

Uses the pinned office-test SSH connector; never restarts application services.
Only the uniquely named labelled test container and its private work directory
are created. The normal Go module cache is reused without removing entries.
"""
import argparse
import datetime
import hashlib
import io
import json
import os
import re
from pathlib import Path
import shlex
import subprocess
import tarfile
import tempfile
import uuid

from office_test_remote import connect


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--output', required=True, type=Path)
    parser.add_argument('--source-ref', help='Archive this exact Git commit instead of working-tree bytes')
    parser.add_argument('--run', default='TestPrepareWebKnowledge|TestWebSearchTargets|TestWebKnowledge|TestAgentSharedWiki')
    parser.add_argument('--package', action='append', dest='packages')
    parser.add_argument('--reuse-cache-from', help='Reuse an earlier task-owned Linux snapshot build cache')
    parser.add_argument('--image', default='knowhub-build/golang:1.26-bookworm-ustc')
    parser.add_argument('--postgres', action='store_true', help='Use a disposable network-isolated PG17 container')
    parser.add_argument('--require-postgres-test', action='append', default=[],
                        help='Require an explicit PASS for this test /postgres subtest')
    args = parser.parse_args()
    root = Path(__file__).resolve().parents[2]
    if args.require_postgres_test and not args.postgres:
        raise ValueError('Explicit PostgreSQL subtests require --postgres')
    if any(not re.fullmatch(r'Test[A-Za-z0-9_]+', name) for name in args.require_postgres_test):
        raise ValueError('Expected exact PostgreSQL test names')
    if args.image != 'knowhub-build/golang:1.26-bookworm-ustc' and not re.fullmatch(
            r'knowhub-cross-space-test:[0-9a-f]{12}', args.image):
        raise ValueError('Expected the existing build image or an exact task-owned test image')
    args.output.mkdir(parents=True, exist_ok=True)
    name = 'knowhub-cross-space-linux-' + uuid.uuid4().hex[:12]
    remote_dir = '/mnt/sata0/knowhub-feishu-v2-builds/' + name
    cache_options = []
    if args.reuse_cache_from:
        if not re.fullmatch(r'knowhub-cross-space-linux-[0-9a-f]{12}', args.reuse_cache_from):
            raise ValueError('Expected an exact task-owned Linux snapshot name')
        prior_cache = '/mnt/sata0/knowhub-feishu-v2-builds/' + args.reuse_cache_from + '/.go-cache'
        cache_options = ['-v', prior_cache + ':/reuse-cache', '-e', 'GOCACHE=/reuse-cache']
    receipt = {'status': 'FAIL', 'container': name, 'remote_directory': remote_dir,
               'build_cache_snapshot': args.reuse_cache_from or name, 'image': args.image,
               'started_at_utc': datetime.datetime.now(datetime.timezone.utc).isoformat(),
               'go_package_timeout': '20m', 'runner_timeout_seconds': 2400,
               'postgres_enabled': args.postgres, 'required_postgres_tests': args.require_postgres_test}
    source_commit = None
    if args.source_ref:
        source_commit = subprocess.check_output(
            ['git', 'rev-parse', '--verify', '--end-of-options', args.source_ref + '^{commit}'], cwd=root,
        ).decode().strip()
        if not re.fullmatch(r'[0-9a-f]{40}', source_commit):
            raise ValueError('Expected an exact Git commit')
        receipt['source_commit'] = source_commit
    names = subprocess.check_output(
        ['git', 'ls-files', '-z', '--cached', '--others', '--exclude-standard'], cwd=root,
    ).decode().split('\0')
    # Backend source and tracked fixtures; exclude local secrets and generated evidence.
    names = sorted({n for n in names if n and (not n.startswith(
        ('frontend/', 'docs/', 'website-docs/', '.git', 'scripts/', 'images/'))
        or n.startswith('docs/') and n.count('/') == 1 and n.endswith('.go')) and (root / n).is_file()
        and not n.startswith('.env')})
    receipt['source_sha256'] = {}
    with tempfile.TemporaryDirectory(prefix=name) as temporary:
        archive = Path(temporary) / 'source.tar.gz'
        reference_archive = Path(temporary) / 'reference.tar'
        if source_commit:
            with reference_archive.open('wb') as target:
                subprocess.run(['git', '-c', 'core.autocrlf=false', 'archive', '--format=tar', source_commit], cwd=root,
                               stdout=target, check=True)
        with tarfile.open(archive, 'w:gz') as tar:
            if source_commit:
                with tarfile.open(reference_archive, 'r:') as reference:
                    for entry in reference:
                        n = entry.name
                        root_doc_go = n.startswith('docs/') and n.count('/') == 1 and n.endswith('.go')
                        if not entry.isfile() or n.startswith('.env') or (n.startswith(
                                ('frontend/', 'docs/', 'website-docs/', '.git', 'scripts/', 'images/'))
                                and not root_doc_go):
                            continue
                        if n.startswith('/') or '..' in Path(n).parts or '\\' in n:
                            raise RuntimeError('Unsafe Git source archive path')
                        data = reference.extractfile(entry).read()
                        receipt['source_sha256'][n] = hashlib.sha256(data).hexdigest()
                        tar.addfile(entry, io.BytesIO(data))
            for n in ([] if source_commit else names):
                original = root / n
                source = original.resolve()
                if not source.is_relative_to(root.resolve()) or original.is_symlink():
                    raise RuntimeError('Unsafe source archive path')
                # Hash exactly the bytes archived, even if another independent
                # edit lands while this large checkout is being snapshotted.
                data = source.read_bytes()
                receipt['source_sha256'][n] = hashlib.sha256(data).hexdigest()
                entry = tar.gettarinfo(str(source), arcname=n)
                entry.size = len(data)
                tar.addfile(entry, io.BytesIO(data))
            manifest = json.dumps(receipt['source_sha256'], sort_keys=True).encode('utf-8')
            entry = tarfile.TarInfo('.cross-workspace-source-manifest.json')
            entry.size = len(manifest)
            entry.mode = 0o600
            tar.addfile(entry, io.BytesIO(manifest))
            receipt['source_manifest_sha256'] = hashlib.sha256(manifest).hexdigest()
        receipt['archive_sha256'] = hashlib.sha256(archive.read_bytes()).hexdigest()
        with connect() as client:
            remote_script = (
                "import os,socket,pathlib\n"
                "assert socket.gethostname()=='aqyfzx10' and os.geteuid()==1000\n"
                f"p=pathlib.Path({remote_dir!r}); assert not p.exists(); p.mkdir(mode=0o700)\n"
            )
            if args.reuse_cache_from:
                remote_script += f"cache=pathlib.Path({prior_cache!r}); assert cache.is_dir() and os.access(cache,os.W_OK)\n"
            if args.image.startswith('knowhub-cross-space-test:'):
                remote_script += (
                    "import subprocess\n"
                    f"label=subprocess.check_output(['docker','image','inspect','--format',"
                    f"'{{{{index .Config.Labels \"knowhub.task\"}}}}',{args.image!r}],text=True,timeout=10)\n"
                    "assert label.strip()=='cross-workspace-qa'\n"
                )
            _, out, err = client.exec_command('python3 -c ' + shlex.quote(remote_script))
            if out.channel.recv_exit_status():
                raise RuntimeError(err.read().decode()[-1000:])
            with client.open_sftp() as sftp:
                sftp.put(str(archive), remote_dir + '/source.tar.gz')
            packages = args.packages or ['./internal/application/service']
            database_options = []
            if args.postgres:
                database_options = ['--network', 'container:' + name + '-pg', '-e',
                                    'WEKNORA_REPOSITORY_TEST_POSTGRES_DSN=__TASK_POSTGRES_DSN__']
            command = ['docker', 'run', '--rm', '--name', name,
                       '--label', 'knowhub.task=cross-workspace-qa', '--memory', '8g',
                       '--memory-swap', '8g', '--cpus', '2', '--pids-limit', '512',
                       '--user', '1000:1000', '-e', 'GOMAXPROCS=2', '-e', 'GOCACHE=/work/.go-cache',
                       '-v', remote_dir + ':/work',
                       '-v', '/home/aqyfzx/go/pkg/mod:/go/pkg/mod', '-w', '/work',
                       *cache_options,
                       *database_options,
                       args.image,
                       'go', 'test', '-p', '1', '-timeout', '20m', '-count=1', '-v', *packages, '-run', args.run]
            script = (
                "import hashlib,pathlib,subprocess,tarfile,json\n"
                f"p=pathlib.Path({remote_dir!r}); name={name!r}\n"
                f"assert hashlib.sha256((p/'source.tar.gz').read_bytes()).hexdigest()=={receipt['archive_sha256']!r}\n"
                "with tarfile.open(p/'source.tar.gz') as t:\n"
                " assert all(not m.name.startswith('/') and '..' not in pathlib.PurePosixPath(m.name).parts "
                "and m.isfile() for m in t.getmembers())\n"
                " t.extractall(p)\n"
                "manifest=(p/'.cross-workspace-source-manifest.json').read_bytes()\n"
                f"assert hashlib.sha256(manifest).hexdigest()=={receipt['source_manifest_sha256']!r}\n"
                "for entry,digest in json.loads(manifest).items():\n"
                " assert hashlib.sha256((p/entry).read_bytes()).hexdigest()==digest\n"
                f"command={command!r}\n"
                "pg_started=False; pg_name=name+'-pg'; password=''\n"
                "code=124\n"
                "try:\n"
                + (
                    " import secrets,time,os\n"
                    " password=secrets.token_hex(24)\n"
                    " secret=p/'pg-password'; secret.write_text(password); secret.chmod(0o600)\n"
                    " pg=subprocess.run(['docker','run','--detach','--name',pg_name,'--network','none',"
                    "'--label','knowhub.task=cross-workspace-qa','--memory','512m','--cpus','1',"
                    "'-v',str(secret)+':/run/secrets/pg-password:ro','-e',"
                    "'POSTGRES_PASSWORD_FILE=/run/secrets/pg-password','-e','POSTGRES_DB=workspace_scope',"
                    "'paradedb/paradedb:v0.22.2-pg17'],capture_output=True,text=True,timeout=30)\n"
                    " if pg.returncode: raise RuntimeError('Disposable PostgreSQL startup failed')\n"
                    " pg_started=True\n"
                    " for attempt in range(120):\n"
                    "  ready=subprocess.run(['docker','exec',pg_name,'pg_isready','-h','127.0.0.1',"
                    "'-U','postgres','-d','workspace_scope'],capture_output=True,timeout=5)\n"
                    "  if ready.returncode==0: break\n"
                    "  time.sleep(0.25)\n"
                    " else: raise RuntimeError('Disposable PostgreSQL TCP readiness failed')\n"
                    " dsn='postgres://postgres:'+password+'@127.0.0.1:5432/workspace_scope?sslmode=disable'\n"
                    " command=[part.replace('__TASK_POSTGRES_DSN__',dsn) for part in command]\n"
                    if args.postgres else ""
                ) +
                " with open(p/'test-output.txt','wb') as log:\n"
                "  code=subprocess.run(command,stdout=log,stderr=subprocess.STDOUT,timeout=2400).returncode\n"
                "except subprocess.TimeoutExpired:\n"
                " label=subprocess.run(['docker','inspect','--format',"
                "'{{index .Config.Labels \"knowhub.task\"}}',name],capture_output=True,text=True,timeout=10)\n"
                " if label.returncode==0 and label.stdout.strip()=='cross-workspace-qa':\n"
                "  subprocess.run(['docker','rm','--force',name],capture_output=True,check=True,timeout=30)\n"
                "finally:\n"
                " if pg_started:\n"
                "  label=subprocess.check_output(['docker','inspect','--format',"
                "'{{index .Config.Labels \"knowhub.task\"}}',pg_name],text=True,timeout=10)\n"
                "  assert label.strip()=='cross-workspace-qa'\n"
                "  subprocess.run(['docker','rm','--force',pg_name],capture_output=True,check=True,timeout=30)\n"
                " if password and (p/'test-output.txt').is_file():\n"
                "  log=p/'test-output.txt'; log.write_text(log.read_text(errors='replace').replace(password,'[redacted]'))\n"
                " if (p/'pg-password').is_file(): (p/'pg-password').unlink()\n"
                "(p/'exit-code.txt').write_text(str(code))\n"
                "print(json.dumps({'exit_code':code,'postgres_container_removed':pg_started}))\n"
            )
            compile(script, 'isolated-linux-runner', 'exec')
            print('Linux source snapshot uploaded; running bounded tests.', flush=True)
            _, out, err = client.exec_command('python3 -u -c ' + shlex.quote(script), timeout=2500)
            result = out.read().decode()
            error = err.read().decode()
            status = out.channel.recv_exit_status()
            if status:
                receipt['runner_error'] = error[-2000:]
            else:
                receipt.update(json.loads(result))
                with client.open_sftp() as sftp:
                    sftp.get(remote_dir + '/test-output.txt', str(args.output / 'linux-test.txt'))
                output_file = args.output / 'linux-test.txt'
                raw_output = output_file.read_bytes()
                receipt['raw_test_output_sha256'] = hashlib.sha256(raw_output).hexdigest()
                receipt['output_normalization'] = 'tabs expanded to 4 spaces; trailing whitespace and CR removed'
                output_file.write_bytes(('\n'.join(line.expandtabs(4).rstrip()
                    for line in raw_output.decode('utf-8', 'replace').splitlines()) + '\n').encode('utf-8'))
                receipt['status'] = 'PASS' if receipt['exit_code'] == 0 else 'FAIL'
                if args.postgres:
                    output_text = output_file.read_text(encoding='utf-8')
                    receipt['postgres_subtests_passed'] = all(
                        'PASS: ' + name + '/postgres' in output_text for name in args.require_postgres_test)
                    if not receipt['postgres_subtests_passed']:
                        receipt['status'] = 'FAIL'
            # Keep failed snapshots for diagnosis; never recursively remove remote paths.
            receipt['finished_at_utc'] = datetime.datetime.now(datetime.timezone.utc).isoformat()
            (args.output / 'linux-result.json').write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf-8')
            print(json.dumps({k: receipt[k] for k in ('status', 'container', 'remote_directory')}))
    raise SystemExit(0 if receipt['status'] == 'PASS' else 1)


if __name__ == '__main__':
    main()
