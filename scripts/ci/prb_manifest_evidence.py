"""Fail closed on absent/skip/fail tests; never publish arbitrary test output."""
import json
import pathlib
import re
import sys
from collections import Counter

REQUIRED = json.loads(pathlib.Path(__file__).with_name("prb_manifest_required.json").read_text())


def collect(source, raw_root, output_root):
    if not re.fullmatch(r"[0-9a-f]{40}", source):
        raise ValueError("exact source SHA required")
    output_root.mkdir(parents=True, exist_ok=True)
    problems = []
    summary = {"source_sha": source, "suites": {}}
    try:
        versions = (raw_root / "versions.txt").read_text(encoding="ascii")
        # Only the three catalog values may reach the artifact. Reject extra
        # rows, absent extensions and any non-PG17 server.
        version = r"[0-9]{1,4}(?:\.[0-9]{1,4}){1,3}"
        match = re.fullmatch(rf"(17[0-9]{{4}})\|({version})\|({version})\n?", versions)
        if not match:
            raise ValueError
        summary["extension_versions"] = dict(zip(("server_version_num", "vector", "pg_search"), match.groups()))
    except (OSError, ValueError):
        problems.append("missing or invalid PG17, vector or pg_search version evidence")
    for suite, required in REQUIRED.items():
        passed = Counter()
        package_pass = False
        safe_events = []
        try:
            for line in (raw_root / (suite + ".jsonl")).read_text().splitlines():
                event = json.loads(line)
                action, name = event.get("Action"), event.get("Test")
                if action in ("fail", "skip"):
                    problems.append(suite + ": failed or skipped test")
                if action == "pass":
                    if name:
                        passed[name] += 1
                    else:
                        package_pass = True
                safe_events.append({key: event[key] for key in ("Time", "Action", "Package", "Test", "Elapsed") if key in event})
        except (OSError, ValueError):
            problems.append(suite + ": missing or invalid test stream")
        missing = sorted(set(required) - set(passed))
        if any(passed[name] != 1 for name in required if name in passed):
            problems.append(suite + ": duplicate required PASS")
        if missing or not package_pass:
            problems.append(suite + ": missing required PASS")
        summary["suites"][suite] = {"required": required, "missing": missing, "package_pass": package_pass}
        (output_root / (suite + ".jsonl")).write_text("".join(json.dumps(event) + "\n" for event in safe_events))
    summary["problems"] = problems
    (output_root / "test-summary.json").write_text(json.dumps(summary, indent=2) + "\n")
    return not problems


if __name__ == "__main__":
    ok = collect(sys.argv[1], pathlib.Path(sys.argv[2]), pathlib.Path(sys.argv[3]))
    sys.exit(0 if ok else 1)
