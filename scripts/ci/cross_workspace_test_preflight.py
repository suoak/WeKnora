"""Read-only preflight on the existing pinned KnowHub test host.

Uses the established CurrentUser-DPAPI connector; never accepts or prints keys,
passwords, container environment, application data, or database connection URLs.
This does not deploy services or count as functional acceptance.
"""
import json
from pathlib import Path

from office_test_remote import connect, execute


REMOTE_CHECK = r'''
import datetime, json, os, shutil, socket, subprocess
assert socket.gethostname() == 'aqyfzx10' and os.geteuid() == 1000
def command(argv):
    result = subprocess.run(argv, capture_output=True, text=True, timeout=15)
    return {'exit_code': result.returncode, 'stdout': result.stdout.strip()}
disk = shutil.disk_usage('/mnt/sata0')
result = {
    'checked_at_utc': datetime.datetime.now(datetime.timezone.utc).isoformat(),
    'host_verified': True,
    'disk_free_bytes': disk.free,
    'cpu_count': os.cpu_count(),
    'docker': command(['docker', 'version', '--format', '{{.Server.Version}}']),
    'go': command(['sh', '-c', 'command -v go || true']),
    'psql': command(['sh', '-c', 'command -v psql || true']),
    'existing_test_containers': command(['docker', 'ps', '--filter',
        'name=knowhub-office-guard-test', '--format',
        '{{.Names}}\t{{.Status}}\t{{.Ports}}']),
    'available_memory': command(['sh', '-c', 'grep MemAvailable /proc/meminfo']),
}
images = command(['docker', 'image', 'ls', '--format', '{{.Repository}}:{{.Tag}}'])
result['postgres_images'] = {'exit_code': images['exit_code'], 'images': [
    image for image in images['stdout'].splitlines()
    if any(name in image.lower() for name in ('postgres', 'paradedb', 'pgvector'))
]}
print(json.dumps(result))
'''


if __name__ == '__main__':
    import argparse

    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    # execute streams only our bounded, non-secret preflight result.
    with connect() as client:
        import contextlib
        import io

        capture = io.StringIO()
        with contextlib.redirect_stdout(capture):
            status = execute(client, REMOTE_CHECK, timeout=60)
        if status:
            raise SystemExit(status)
        receipt = json.loads(capture.getvalue())
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf-8')
    print(json.dumps(receipt))
