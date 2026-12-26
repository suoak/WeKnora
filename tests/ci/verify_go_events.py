"""Require actual Go run/pass events and reject every skipped/failed subtest."""
import argparse
import json
from pathlib import Path


def verify(events, required):
    if not required:
        raise ValueError("empty required test list")
    failures = [e for e in events if e.get("Action") in ("skip", "fail", "build-fail")]
    if failures:
        raise ValueError("skipped or failed test/package: " + str(failures[0].get("Test", failures[0].get("Package", "build"))))
    ran = {e.get("Test") for e in events if e.get("Action") == "run"}
    passed = {e.get("Test") for e in events if e.get("Action") == "pass"}
    missing = set(required) - (ran & passed)
    if missing:
        raise ValueError("missing run/pass: " + ", ".join(sorted(missing)))


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("log")
    parser.add_argument("--required", required=True)
    parser.add_argument("--group", required=True)
    args = parser.parse_args()
    required = json.loads(Path(args.required).read_text(encoding="utf-8"))[args.group]
    events = [json.loads(line) for line in Path(args.log).read_text(encoding="utf-8").splitlines() if line.startswith("{")]
    verify(events, required)
    print(f"Verified {len(required)} required tests; no skips, failures or empty selection")


if __name__ == "__main__":
    main()
