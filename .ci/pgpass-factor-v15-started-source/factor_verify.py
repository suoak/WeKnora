"""Copy only fixed synthetic experiment files; reject links and extra entries."""
import hashlib
from pathlib import Path
import re
import shutil
import sys

FILES=frozenset(['FACTOR_EXPECTATIONS.json', 'IMAGE.json', 'README.md', 'cleanup_owned.py', 'client_diagnostic.py', 'client_legacy.py', 'contracts.py', 'factor_probe.py', 'factor_verify.py', 'fixture_guard.py', 'runtime_probe.py', 'mount_policy.py', 'test_fixture_guard.py', 'test_kernel_access.py', 'test_source_diagnostics.py', 'test_started_source.py', 'preflight_image.py', 'probe.py', 'test_factor.py', 'watch_defaults.pl'])

def stage(source,target):
    source,target=Path(source),Path(target)
    if source.is_symlink() or not source.is_dir():
        raise ValueError('SOURCE_INVALID')
    entries=list(source.iterdir())
    if {x.name for x in entries}!=FILES|{'SHA256SUMS.txt'}:
        raise ValueError('UNAPPROVED_FILES')
    if any(x.is_symlink() or not x.is_file() for x in entries):
        raise ValueError('LINK_OR_NONFILE')
    expected={}
    for line in (source/'SHA256SUMS.txt').read_text(encoding='ascii').splitlines():
        m=re.fullmatch(r'([0-9a-f]{64})  ([A-Za-z0-9_.-]+)',line)
        if not m or m[2] in expected:
            raise ValueError('MANIFEST_INVALID')
        expected[m[2]]=m[1]
    if set(expected)!=FILES:
        raise ValueError('MANIFEST_SCOPE_INVALID')
    for name,h in expected.items():
        if hashlib.sha256((source/name).read_bytes()).hexdigest()!=h:
            raise ValueError('HASH_MISMATCH')
    if target.exists() or target.is_symlink():
        raise ValueError('TARGET_EXISTS')
    target.mkdir(mode=0o755)
    for name in sorted(FILES|{'SHA256SUMS.txt'}):
        shutil.copyfile(source/name,target/name,follow_symlinks=False)
        (target/name).chmod(0o444)
    for name,h in expected.items():
        if hashlib.sha256((target/name).read_bytes()).hexdigest()!=h:
            raise ValueError('STAGING_HASH_MISMATCH')
    return len(FILES)

if __name__=='__main__':
    if len(sys.argv)!=3:
        raise SystemExit('source and fresh target required')
    print('STAGED_SYNTHETIC_FILES='+str(stage(sys.argv[1],sys.argv[2])))
