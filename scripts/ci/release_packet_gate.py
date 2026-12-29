"""Home-only gate for trusted app replacement entries. Never deploys from CI."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import runpy
import sys

HERE = Path(__file__).resolve().parent
packet = runpy.run_path(str(HERE / "audit_release.py"))
material = runpy.run_path(str(HERE / "release_material.py"))
need = packet["need"]


def check(args):
    need(not args.entry.is_symlink(), "entry_symlink")
    summary = packet["audit"](args)
    summary["artifact"] = material["verify"]("app", args.app, args.commit)
    binding = packet["const"](args.entry.read_bytes(), "EXPECTED_BINDING")
    digest = hashlib.sha256()
    with (args.app / "WeKnora").open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(chunk)
    need(binding["server_sha256"] == digest.hexdigest(), "binary_mismatch")
    return summary


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("entry", type=Path)
    parser.add_argument("manifest_sha")
    parser.add_argument("commit")
    parser.add_argument("app", type=Path)
    parser.set_defaults(history=False)
    parser.add_argument("--execute-once", action="store_true")
    args = parser.parse_args()
    summary = check(args)
    print(json.dumps(summary, sort_keys=True), flush=True)
    if not args.execute_once:
        return
    need(not os.environ.get("GITHUB_ACTIONS") and not os.environ.get("CI"), "ci_forbidden")
    # Only an independently approved, pinned Home entry may be loaded.
    # The entry owns the atomic once marker, recovery and outcome journal.
    entry = runpy.run_path(str(args.entry.resolve(strict=True)))
    check(args)
    result = entry["execute_once"]()
    status = result.get("status") if isinstance(result, dict) else None
    need(isinstance(status, str) and re.fullmatch("REPLACED_[a-zA-Z0-9_]+_ANON_401", status),
         "inspect_release_journal_before_retry")
    need(result.get("source_sha") == args.commit and result.get("migration") is False,
         "inspect_release_journal_before_retry")
    print(json.dumps({"status": status, "business_verified": False}))


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        print(json.dumps({"status": "stopped", "error_type": type(exc).__name__}), file=sys.stderr)
        sys.exit(1)
