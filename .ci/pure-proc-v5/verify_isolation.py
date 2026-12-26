"""Fail before native tests unless the intended container isolation is present."""
import errno
import json
import os
from pathlib import Path
import resource
import socket
import sys
from mount_policy import check_mounts

def main():
    if sys.platform != 'linux' or os.geteuid() == 0:
        raise ValueError('NONROOT_LINUX_REQUIRED')
    if set(os.environ) - {'PATH', 'TMPDIR', 'PYTHONDONTWRITEBYTECODE', 'LC_CTYPE'}:
        raise ValueError('UNCLEAN_ENVIRONMENT')
    if os.environ.get('PATH') != '/usr/local/bin:/usr/bin:/bin' or os.environ.get('TMPDIR') != '/tmp':
        raise ValueError('UNEXPECTED_RUNTIME_PATHS')
    if set(os.listdir('/sys/class/net')) != {'lo'}:
        raise ValueError('NONLOOPBACK_NETWORK_INTERFACE')
    routes = Path('/proc/net/route').read_text(encoding='ascii').splitlines()[1:]
    if any(len(r.split()) > 1 and r.split()[1] == '00000000' for r in routes):
        raise ValueError('DEFAULT_ROUTE_PRESENT')
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.settimeout(.5)
        rc = sock.connect_ex(('192.0.2.1', 9))
        if rc not in (errno.ENETUNREACH, errno.EACCES, errno.EPERM, errno.EHOSTUNREACH, errno.EADDRNOTAVAIL):
            raise ValueError('OUTBOUND_NETWORK_NOT_BLOCKED')
    mounts = check_mounts(Path('/proc/self/mountinfo').read_text(encoding='ascii'))
    limit = Path('/sys/fs/cgroup/pids.max').read_text(encoding='ascii').strip()
    if not limit.isdigit() or not 1 <= int(limit) <= 64:
        raise ValueError('CGROUP_PROCESS_LIMIT_MISSING')
    status = Path('/proc/self/status').read_text(encoding='ascii')
    fields = dict(line.split(':', 1) for line in status.splitlines() if ':' in line)
    if int(fields['CapEff'].strip(), 16) != 0 or fields['NoNewPrivs'].strip() != '1':
        raise ValueError('PRIVILEGE_BOUNDARY_MISSING')
    print('ISOLATION_EVIDENCE=' + json.dumps(dict(mounts, euid=os.geteuid(),
          pids_max=int(limit), outbound_connect_errno=errno.errorcode[rc],
          network_interfaces=['lo'], capabilities=0, no_new_privileges=True), sort_keys=True))

if __name__ == '__main__':
    main()
