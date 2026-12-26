"""Fail closed on missing/empty/skipped Go evidence; never print test payloads."""

import argparse
import json
import os
from pathlib import Path
import re
import subprocess
import sys


def requirements(group):
    groups = json.loads(Path(__file__).with_name("required.json").read_text())
    required = groups[group]
    if not required:
        raise ValueError("empty required packages")
    names = set()
    for package, tests in required.items():
        if not package.startswith("github.com/Tencent/WeKnora/internal/") or not tests:
            raise ValueError("invalid required package")
        for name in tests:
            if not re.fullmatch(r"Test[A-Za-z0-9_]+", name) or name in names:
                raise ValueError("invalid or duplicate required test")
            names.add(name)
    return required


def pattern(required):
    return "^(" + "|".join(re.escape(n) for tests in required.values() for n in tests) + ")$"


def verify(required, text, exit_code):
    if exit_code != 0:
        raise ValueError("go test exited nonzero")
    rows = [json.loads(line) for line in text.splitlines() if line.strip()]
    if not rows or any(not isinstance(row, dict) for row in rows):
        raise ValueError("empty or invalid JSON evidence")
    started, run, passed, package_pass = set(), set(), set(), set()
    for row in rows:
        action, package, test = row.get("Action"), row.get("Package"), row.get("Test")
        if action in ("skip", "fail", "build-fail"):
            raise ValueError("skip, test failure or build failure")
        if not isinstance(action, str):
            raise ValueError("missing event action")
        if package and package not in required:
            raise ValueError("unexpected test package")
        if action == "start":
            started.add(package)
        if action == "run" and test:
            run.add((package, test))
        if action == "pass":
            if test:
                passed.add((package, test))
            else:
                package_pass.add(package)
    needed = {(p, n) for p, names in required.items() for n in names}
    if not needed or not needed <= run or not needed <= passed:
        raise ValueError("required tests missing run or pass")
    if not set(required) <= started or not set(required) <= package_pass:
        raise ValueError("package did not start and finish successfully")
    # A truncated stream must not hide an unfinished subtest after its run event.
    if not run <= passed:
        raise ValueError("selected test did not finish successfully")
    return {"required_passed": len(needed), "test_pass_events": len(passed), "packages": sorted(package_pass)}


def bind_source(checkout, tree, parents, github_sha, head, base, event):
    if not all(re.fullmatch(r"[0-9a-f]{40}", v) for v in [checkout, tree, github_sha, head] + parents):
        raise ValueError("invalid source object")
    if checkout != github_sha:
        raise ValueError("checkout does not match event SHA")
    if event == "pull_request":
        if not re.fullmatch(r"[0-9a-f]{40}", base) or parents != [base, head]:
            raise ValueError("unexpected PR merge parents")
    elif event == "workflow_dispatch":
        if checkout != head or base:
            raise ValueError("dispatch is not the exact source head")
    else:
        raise ValueError("unsupported CI source event")
    return {"checkout_commit": checkout, "checkout_tree": tree, "checkout_parents": parents,
            "source_head": head, "base_head": base, "event": event, "github_sha": github_sha}


def main():
    parser = argparse.ArgumentParser()
    sub = parser.add_subparsers(dest="command", required=True)
    p = sub.add_parser("pattern")
    p.add_argument("group")
    p = sub.add_parser("verify")
    p.add_argument("group")
    p.add_argument("log", type=Path)
    p.add_argument("--exit-code", type=int, required=True)
    p.add_argument("--summary", type=Path, required=True)
    p = sub.add_parser("source")
    p.add_argument("path", type=Path)
    p.add_argument("--head", required=True)
    p.add_argument("--base", default="")
    args = parser.parse_args()
    try:
        if args.command == "pattern":
            print(pattern(requirements(args.group)))
        elif args.command == "verify":
            result = verify(requirements(args.group), args.log.read_text(), args.exit_code)
            args.summary.write_text(json.dumps(result, indent=2) + "\n")
            print(json.dumps(result))
        else:
            def git(*cmd):
                return subprocess.check_output(["git", *cmd], text=True).strip()
            parents = [line.split()[1] for line in git("cat-file", "-p", "HEAD").splitlines()
                       if line.startswith("parent ")]
            result = bind_source(git("rev-parse", "HEAD"), git("rev-parse", "HEAD^{tree}"), parents,
                                 os.environ["GITHUB_SHA"], args.head, args.base, os.environ["GITHUB_EVENT_NAME"])
            result.update({k.lower(): os.environ[k] for k in ("GITHUB_RUN_ID", "GITHUB_RUN_ATTEMPT")})
            args.path.write_text(json.dumps(result, indent=2) + "\n")
    except (ValueError, KeyError, OSError, subprocess.CalledProcessError):
        # No DSN, environment dump, raw test output or decoder exception text.
        print("businessdata HTTP evidence refused", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
