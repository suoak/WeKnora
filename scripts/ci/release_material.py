"""Validate the pinned release workflow's build directories before upload."""
import hashlib
import json
import re
import subprocess
import sys
from pathlib import Path

CONTENTS = {
    "app": {"WeKnora", "libanydoc_go.a", "native-inputs.sha256", "ldd.txt",
            "go-build-info.txt", "rust-version.txt"},
    "linux-tests": {"service.test", "metric.test"},
    "frontend": {"frontend-dist.tar.gz"},
}


def require(condition, reason):
    if not condition:
        raise ValueError(reason)


def revision(expected):
    require(re.fullmatch("[a-f0-9]{40}", expected), "invalid_revision")
    head = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    require(head == expected, "checkout_mismatch")


def verify(kind, root, expected):
    require(re.fullmatch("[a-f0-9]{40}", expected), "invalid_revision")
    files = CONTENTS[kind] | {"source-sha.txt"}
    require(root.is_dir() and not root.is_symlink(), "invalid_directory")
    require({p.name for p in root.iterdir()} == files | {"SHA256SUMS"}, "inventory")
    for path in root.iterdir():
        require(not path.is_symlink() and path.is_file() and path.stat().st_size, "invalid_file")
    require((root / "source-sha.txt").read_bytes() == (expected + "\n").encode(), "source_mismatch")
    raw = (root / "SHA256SUMS").read_bytes()
    seen = set()
    for line in raw.decode("ascii").splitlines():
        digest, sep, name = line.partition("  ")
        require(sep and name in files and name not in seen, "checksum_inventory")
        seen.add(name)
        actual = hashlib.sha256()
        with (root / name).open("rb") as stream:
            for chunk in iter(lambda: stream.read(1024 * 1024), b""):
                actual.update(chunk)
        require(actual.hexdigest() == digest, "checksum_mismatch")
    require(seen == files, "missing_checksum")
    return {"kind": kind, "revision": expected, "sha256sums": hashlib.sha256(raw).hexdigest()}


if __name__ == "__main__":
    revision(sys.argv[1])
    if len(sys.argv) == 4:
        print(json.dumps(verify(sys.argv[2], Path(sys.argv[3]), sys.argv[1])))
    elif len(sys.argv) != 2:
        raise SystemExit("expected revision [kind directory]")
