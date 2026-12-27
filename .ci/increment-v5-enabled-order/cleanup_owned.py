from pathlib import Path
import subprocess, re, sys, json
R = Path(__file__).resolve().parent
p = R / 'OWNED_CONTAINER_ID'
if not p.exists():
    print('CLEANUP=UNKNOWN_CREATE' if (R / 'CREATION_STARTED').exists() else 'CLEANUP=NO_CREATE')
    sys.exit(1 if (R / 'CREATION_STARTED').exists() else 0)
cid = p.read_text(encoding='utf-8').strip()
assert re.fullmatch('[0-9a-f]{64}', cid)

def cmd(a):
    return subprocess.run(['docker'] + a, capture_output=True, timeout=20)
r = cmd(['ps', '-a', '--no-trunc', '--filter', 'id=' + cid, '--format', '{{.ID}}'])
assert r.returncode == 0
if not r.stdout.strip():
    print('CLEANUP=CONFIRMED_ABSENT')
    sys.exit(0)
meta = json.loads(cmd(['inspect', cid]).stdout)[0]
assert meta['Id'] == cid and meta['Config']['Labels'].get('synthetic-increment-v5-enabled') == '1' and (meta['HostConfig']['NetworkMode'] == 'none')
assert meta['Image'] == 'sha256:144950fc417143e9cb6b561a4d141a9f582700f442d0713c722a3c39a3d5b5ff'
assert cmd(['rm', '-f', cid]).returncode == 0
r = cmd(['ps', '-a', '--no-trunc', '--filter', 'id=' + cid, '--format', '{{.ID}}'])
assert r.returncode == 0 and (not r.stdout.strip())
print('CLEANUP=CONFIRMED_REMOVED')
