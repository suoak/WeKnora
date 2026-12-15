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
    parser.add_argument('--run', default='TestPrepareWebKnowledge|TestWebSearchTargets|TestWebKnowledge|TestAgentSharedWiki')
    parser.add_argument('--package', action='append', dest='packages')
    parser.add_argument('--reuse-cache-from', help='Reuse an earlier task-owned Linux snapshot build cache')
    parser.add_argument('--image', default='knowhub-build/golang:1.26-bookworm-ustc')
    args = parser.parse_args()
    root = Path(__file__).resolve().parents[2]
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
               'go_package_timeout': '20m', 'runner_timeout_seconds': 2400}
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
        with tarfile.open(archive, 'w:gz') as tar:
            for n in names:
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
            command = ['docker', 'run', '--rm', '--name', name,
                       '--label', 'knowhub.task=cross-workspace-qa', '--memory', '8g',
                       '--memory-swap', '8g', '--cpus', '2', '--pids-limit', '512',
                       '--user', '1000:1000', '-e', 'GOMAXPROCS=2', '-e', 'GOCACHE=/work/.go-cache',
                       '-v', remote_dir + ':/work',
                       '-v', '/home/aqyfzx/go/pkg/mod:/go/pkg/mod', '-w', '/work',
                       *cache_options,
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
                "code=124\n"
                "try:\n"
                " with open(p/'test-output.txt','wb') as log:\n"
                "  code=subprocess.run(command,stdout=log,stderr=subprocess.STDOUT,timeout=2400).returncode\n"
                "except subprocess.TimeoutExpired:\n"
                " label=subprocess.run(['docker','inspect','--format',"
                "'{{index .Config.Labels \"knowhub.task\"}}',name],capture_output=True,text=True,timeout=10)\n"
                " if label.returncode==0 and label.stdout.strip()=='cross-workspace-qa':\n"
                "  subprocess.run(['docker','rm','--force',name],capture_output=True,check=True,timeout=30)\n"
                "(p/'exit-code.txt').write_text(str(code))\n"
                "print(json.dumps({'exit_code':code}))\n"
            )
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
            # Keep failed snapshots for diagnosis; never recursively remove remote paths.
            receipt['finished_at_utc'] = datetime.datetime.now(datetime.timezone.utc).isoformat()
            (args.output / 'linux-result.json').write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf-8')
            print(json.dumps({k: receipt[k] for k in ('status', 'container', 'remote_directory')}))
    raise SystemExit(0 if receipt['status'] == 'PASS' else 1)


if __name__ == '__main__':
    main()
