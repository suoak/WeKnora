"""Build an isolated test image with Python tools and SQLite development headers.

Does not modify the shared base image or any running application container.
"""
import argparse
import datetime
import hashlib
import json
from pathlib import Path
import shlex
import uuid

from office_test_remote import connect


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    args.output.mkdir(parents=True, exist_ok=True)
    image = 'knowhub-cross-space-test:' + uuid.uuid4().hex[:12]
    dockerfile = (
        'FROM knowhub-build/golang:1.26-bookworm-ustc\n'
        'USER root\n'
        'RUN apt-get update && apt-get install -y --no-install-recommends python3-venv libsqlite3-dev\n'
        'COPY --from=ghcr.io/astral-sh/uv:0.12.4 /uv /usr/local/bin/uv\n'
        'RUN python3 -c "import ensurepip" && uv --version && test -f /usr/include/sqlite3.h\n'
        'USER 1000:1000\n'
    )
    receipt = {'image': image, 'status': 'FAIL',
               'started_at_utc': datetime.datetime.now(datetime.timezone.utc).isoformat()}
    code = (
        'import os,socket,subprocess,json\n'
        "assert socket.gethostname()=='aqyfzx10' and os.geteuid()==1000\n"
        "assert os.statvfs('/mnt/sata0').f_bavail*os.statvfs('/mnt/sata0').f_frsize>10*1024**3\n"
        "for base in ['knowhub-build/golang:1.26-bookworm-ustc','ghcr.io/astral-sh/uv:0.12.4']:\n"
        " subprocess.run(['docker','image','inspect',base],stdout=subprocess.DEVNULL,check=True,timeout=10)\n"
        f'image={image!r}; source={dockerfile!r}\n'
        "run=subprocess.run(['docker','build','--pull=false','--memory','2g',"
        "'--cpu-period','100000','--cpu-quota','200000','--label','knowhub.task=cross-workspace-qa',"
        "'-t',image,'-'],input=source.encode(),stdout=subprocess.PIPE,stderr=subprocess.STDOUT,timeout=600)\n"
        "image_id=''\n"
        "if run.returncode==0:\n"
        " image_id=subprocess.check_output(['docker','image','inspect','--format','{{.Id}}',image],text=True,timeout=10).strip()\n"
        "print(json.dumps({'exit_code':run.returncode,'image_id':image_id,'build_output':run.stdout.decode('utf-8','replace')}))\n"
    )
    with connect() as client:
        _, out, err = client.exec_command('python3 -u -c ' + shlex.quote(code), timeout=650)
        result, error = out.read().decode(), err.read().decode()
        status = out.channel.recv_exit_status()
        if status:
            receipt['runner_error'] = error[-2000:]
        else:
            result = json.loads(result)
            output = result.pop('build_output')
            receipt['raw_build_output_sha256'] = hashlib.sha256(output.encode('utf-8')).hexdigest()
            normalized = '\n'.join(line.rstrip() for line in output.expandtabs(4).splitlines()) + '\n'
            (args.output / 'image-build.txt').write_bytes(normalized.encode('utf-8'))
            receipt.update(result)
            receipt['status'] = 'PASS' if receipt['exit_code'] == 0 else 'FAIL'
    receipt['finished_at_utc'] = datetime.datetime.now(datetime.timezone.utc).isoformat()
    (args.output / 'image-result.json').write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf-8')
    print(json.dumps(receipt))
    raise SystemExit(0 if receipt['status'] == 'PASS' else 1)


if __name__ == '__main__':
    main()
