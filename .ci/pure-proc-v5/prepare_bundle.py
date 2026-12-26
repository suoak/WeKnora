"""Verify and copy only the synthetic test allowlist into an empty staging dir."""
import hashlib
from pathlib import Path
import re
import shutil
import sys

FILES = frozenset({'proc_only.py', 'test_native.py', 'verify_isolation.py',
                   'mount_policy.py', 'test_isolation.py', 'prepare_bundle.py', 'README.md'})

def stage(source, target):
    source, target = Path(source), Path(target)
    if source.is_symlink() or not source.is_dir():
        raise ValueError('SOURCE_NOT_REGULAR_DIRECTORY')
    entries = list(source.iterdir())
    if {p.name for p in entries} != FILES | {'SHA256SUMS.txt'}:
        raise ValueError('BUNDLE_FILE_SET_INVALID')
    if any(p.is_symlink() or not p.is_file() for p in entries):
        raise ValueError('SYMLINK_OR_NONFILE_REJECTED')
    lines = (source / 'SHA256SUMS.txt').read_text(encoding='ascii').splitlines()
    expected = {}
    for line in lines:
        match = re.fullmatch(r'([0-9a-f]{64})  ([A-Za-z0-9_.-]+)', line)
        if not match or match[2] in expected:
            raise ValueError('MANIFEST_INVALID')
        expected[match[2]] = match[1]
    if set(expected) != FILES:
        raise ValueError('MANIFEST_FILE_SET_INVALID')
    for name, digest in expected.items():
        if hashlib.sha256((source / name).read_bytes()).hexdigest() != digest:
            raise ValueError('BUNDLE_HASH_MISMATCH')
    if target.exists() or target.is_symlink():
        raise ValueError('STAGING_ALREADY_EXISTS')
    target.mkdir(mode=0o755)
    for name in sorted(FILES | {'SHA256SUMS.txt'}):
        shutil.copyfile(source / name, target / name, follow_symlinks=False)
        (target / name).chmod(0o444)
    if {p.name for p in target.iterdir()} != FILES | {'SHA256SUMS.txt'}:
        raise ValueError('STAGING_FILE_SET_INVALID')
    for name, digest in expected.items():
        if hashlib.sha256((target / name).read_bytes()).hexdigest() != digest:
            raise ValueError('STAGING_HASH_MISMATCH')
    return len(FILES)

if __name__ == '__main__':
    if len(sys.argv) != 3:
        raise SystemExit('source and fresh staging directory required')
    print('STAGED_ALLOWLIST_FILES=' + str(stage(sys.argv[1], sys.argv[2])))
