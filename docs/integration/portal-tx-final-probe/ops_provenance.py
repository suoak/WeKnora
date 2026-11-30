"""OPS ONLY: local Git provenance and artifact hashes; never connects to a DB."""

import argparse
import hashlib
import json
import re
import subprocess
from pathlib import Path

FEATURE_SHA = "d356b8e79bcf9874d90337164a1f7c68cf49599d"
MANIFEST = "docs/integration/portal-tx-final-probe/required-tests.json"


def git(*args):
    return subprocess.check_output(["git", *args])


def validate_contract(manifest):
    assert len(manifest["required_tests"]) == 18
    assert len({(x["package"], x["name"]) for x in manifest["required_tests"]}) == 18
    assert len(set(manifest["required_g_subcases"])) == 10
    assert len(set(manifest["required_source_subcases"])) == 8
    assert len({(x["package"], x["name"]) for x in manifest["required_gate_subcases"]}) == 3
    assert len({(x["package"], x["name"]) for x in manifest["required_owner_subcases"]}) == 3


def validate_source(expected_sha, event_sha):
    assert re.fullmatch(r"[a-f0-9]{40}", expected_sha)
    head = git("rev-parse", "HEAD").decode().strip()
    assert expected_sha == head == event_sha, "expected/event/checkout head mismatch"
    raw = git("show", "HEAD:" + MANIFEST)
    assert raw == git("show", FEATURE_SHA + ":" + MANIFEST), "frozen test manifest changed"
    manifest = json.loads(raw)
    validate_contract(manifest)
    for group in ("protected_production_sources", "protected_foundation_sources"):
        for path, expected in manifest[group].items():
            # Hash canonical Git bytes, never Windows working-tree CRLF bytes.
            blob = git("show", "HEAD:" + path)
            assert hashlib.sha256(blob).hexdigest() == expected, path
    subprocess.run(["git", "diff", "--exit-code", FEATURE_SHA, "HEAD", "--", "*.go"], check=True)
    return head, hashlib.sha256(raw).hexdigest()


def source_snapshot():
    entries = []
    for item in git("ls-tree", "-r", "-z", "--full-tree", "HEAD").split(b"\0"):
        if not item:
            continue
        info, path_bytes = item.split(b"\t", 1)
        _, kind, object_id = info.decode().split()
        path = path_bytes.decode()
        if kind != "blob":
            continue
        if (path.endswith((".go", ".sql")) or path in ("go.mod", "go.sum") or
                path.startswith("docs/integration/portal-tx-final-probe/") or
                path in (".github/workflows/personal-rank-comparison.yml",
                         ".github/workflows/portal-tx-final-probe.yml")):
            entries.append((path, object_id))
    request = "".join(oid + "\n" for _, oid in entries).encode()
    # Only tracked source blobs enter memory. No source content is persisted.
    result = subprocess.run(["git", "cat-file", "--batch"], input=request,
                            stdout=subprocess.PIPE, check=True).stdout
    offset = 0
    hashes = {}
    for path, expected_oid in entries:
        end = result.index(b"\n", offset)
        oid, kind, size = result[offset:end].decode().split()
        assert oid == expected_oid and kind == "blob"
        size = int(size)
        start = end + 1
        blob = result[start:start + size]
        assert len(blob) == size and result[start + size:start + size + 1] == b"\n"
        hashes[path] = hashlib.sha256(blob).hexdigest()
        offset = start + size + 1
    assert offset == len(result)
    return {"head": git("rev-parse", "HEAD").decode().strip(), "feature_base": FEATURE_SHA,
            "encoding": "canonical Git blob bytes; SHA256; no CRLF normalization",
            "files": hashes}


def seal_artifacts(output):
    output.mkdir(parents=True, exist_ok=True)
    snapshot = source_snapshot()
    (output / "final-source-manifest.json").write_text(json.dumps(snapshot, indent=2) + "\n", encoding="utf-8")
    lines = []
    sums = output / "SHA256SUMS"
    assert not sums.is_symlink()
    for path in sorted(output.rglob("*")):
        if path.is_file() and path != sums:
            assert not path.is_symlink()
            name = path.relative_to(output).as_posix()
            assert "\n" not in name and "\r" not in name
            lines.append(hashlib.sha256(path.read_bytes()).hexdigest() + "  " + name)
    sums.write_text("\n".join(lines) + "\n", encoding="utf-8")


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("mode", choices=("prepare", "seal"))
    parser.add_argument("--output", required=True, type=Path)
    parser.add_argument("--expected-sha")
    parser.add_argument("--event-sha")
    args = parser.parse_args()
    if args.mode == "prepare":
        if not args.expected_sha or not args.event_sha:
            parser.error("prepare requires --expected-sha and --event-sha")
        head, manifest_hash = validate_source(args.expected_sha, args.event_sha)
        args.output.mkdir(parents=True, exist_ok=True)
        (args.output / "head.txt").write_text(head + "\n", encoding="utf-8")
        (args.output / "source-manifest.json").write_text(json.dumps(source_snapshot(), indent=2) + "\n", encoding="utf-8")
        (args.output / "source-validation.json").write_text(json.dumps({
            "head": head, "feature_base": FEATURE_SHA, "expected_event_head_equal": True,
            "frozen_manifest_sha256": manifest_hash, "required_roots": 18,
            "G_subcases": 10, "source_fault_subcases": 8, "Go_diff_from_feature": False,
            "review_guard_subcases": 3,
            "transaction_owner_subcases": 3,
            "OPS_OVERRIDE_DO_NOT_MERGE": True,
        }, indent=2) + "\n", encoding="utf-8")
    else:
        # Preserve failure artifacts even when tests/source verification failed.
        # Sealing bytes never changes a failed test disposition into a pass.
        seal_artifacts(args.output)


if __name__ == "__main__":
    main()
