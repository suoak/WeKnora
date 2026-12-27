from pathlib import Path
import sys, hashlib, shutil
(src, dest) = map(Path, sys.argv[1:])
lines = (src / 'SHA256SUMS.txt').read_text(encoding='utf-8').splitlines()
wanted = {}
for line in lines:
    (h, n) = line.split('  ', 1)
    assert '/' not in n and '\\' not in n and (n not in wanted)
    wanted[n] = h
assert {p.name for p in src.iterdir()} == set(wanted) | {'SHA256SUMS.txt'}
for (n, h) in wanted.items():
    p = src / n
    assert p.is_file() and (not p.is_symlink()) and (hashlib.sha256(p.read_bytes()).hexdigest() == h)
for n in wanted:
    shutil.copyfile(src / n, dest / n)
