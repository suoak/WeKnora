"""Strict Docker mount policy for this synthetic scanner test only."""
import re

def unescape(value):
    return re.sub(r'\\([0-7]{3})', lambda m: chr(int(m.group(1), 8)), value)

def parse_mountinfo(text):
    entries = []
    for line in text.splitlines():
        left, separator, right = line.partition(' - ')
        a, b = left.split(), right.split()
        if not separator or len(a) < 6 or len(b) < 3:
            raise ValueError('MOUNTINFO_INVALID')
        entries.append({'root': unescape(a[3]), 'point': unescape(a[4]),
                        'options': set(a[5].split(',')), 'fstype': b[0]})
    return entries

def check_mounts(text):
    mounts = parse_mountinfo(text)
    points = [m['point'] for m in mounts]
    if len(points) != len(set(points)):
        raise ValueError('DUPLICATE_MOUNTPOINT')
    by_point = {m['point']: m for m in mounts}
    for required in ('/', '/bundle', '/tmp', '/proc', '/sys/fs/cgroup'):
        if required not in by_point:
            raise ValueError('REQUIRED_MOUNT_MISSING')
    if 'ro' not in by_point['/']['options'] or 'rw' in by_point['/']['options']:
        raise ValueError('ROOTFS_WRITABLE')
    # /bundle is the sole permitted test-data bind; Docker inspect in the
    # trusted host step also binds this to the verified staging directory.
    if 'ro' not in by_point['/bundle']['options'] or 'rw' in by_point['/bundle']['options']:
        raise ValueError('BUNDLE_WRITABLE')
    tmp = by_point['/tmp']
    if tmp['fstype'] != 'tmpfs' or not {'rw', 'nosuid', 'nodev'} <= tmp['options'] or 'noexec' in tmp['options']:
        raise ValueError('TMP_NOT_EXECUTABLE_SANDBOX')
    kernel = {'/proc': 'proc', '/dev': 'tmpfs', '/dev/pts': 'devpts', '/sys': 'sysfs',
              '/sys/fs/cgroup': 'cgroup2', '/dev/mqueue': 'mqueue', '/dev/shm': 'tmpfs'}
    kernel_ro = {'/proc/bus', '/proc/fs', '/proc/irq', '/proc/sys', '/proc/sysrq-trigger'}
    masks = {'/proc/acpi', '/proc/asound', '/proc/interrupts', '/proc/kcore', '/proc/keys',
             '/proc/latency_stats', '/proc/timer_list', '/proc/timer_stats', '/proc/sched_debug',
             '/proc/scsi', '/sys/firmware', '/sys/devices/virtual/powercap'}
    runtime_files = {'/etc/hosts', '/etc/hostname', '/etc/resolv.conf'}
    for m in mounts:
        p = m['point']
        if p in ('/', '/bundle', '/tmp'):
            continue
        if p in kernel and m['fstype'] == kernel[p]:
            continue
        if p in kernel_ro and m['fstype'] == 'proc' and 'ro' in m['options']:
            continue
        if p in masks and m['fstype'] == 'tmpfs':
            continue
        if p in runtime_files:
            continue
        raise ValueError('UNAPPROVED_MOUNTPOINT')
    return {'root_read_only': True, 'bundle_read_only': True,
            'approved_data_bind_count': 1, 'tmp_executable': True,
            'mount_count': len(mounts)}
