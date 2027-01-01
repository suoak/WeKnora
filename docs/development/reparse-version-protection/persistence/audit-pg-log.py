"""Strict Go JSON stdout audit. Never echo raw diagnostics."""
import argparse
import collections
import hashlib
import json
import math
from pathlib import Path

PACKAGE = "github.com/Tencent/WeKnora/internal/reparseversion"
VERSION = "go version go1.26.0 linux/amd64"


def require(condition):
    if not condition:
        raise ValueError("invalid evidence")


def unique_object(pairs):
    value = {}
    for key, item in pairs:
        require(key not in value)
        value[key] = item
    return value


def invalid_constant(_):
    raise ValueError("nonfinite JSON")


def parse_stdout(data):
    text = data.decode("utf-8")
    require(not text.startswith("\ufeff"))
    lines = text.splitlines()
    require(bool(lines))
    result = []
    for line in lines:
        require(bool(line.strip()))
        event = json.loads(line, object_pairs_hook=unique_object, parse_constant=invalid_constant)
        require(isinstance(event, dict))
        result.append(event)
    return result


def audit_events(events, expected):
    require(len(expected) == 140 and len(set(expected)) == 140)
    expected = set(expected)
    runs, passes, active = collections.Counter(), collections.Counter(), set()
    starts = completed = 0
    sanitized = []
    for event in events:
        require(event.get("Package") == PACKAGE)
        action = event.get("Action")
        require(action in {"start", "run", "pause", "cont", "output", "pass"})
        require(not completed)
        require(set(event) <= {"Time", "Action", "Package", "Test", "Elapsed", "Output"})
        if "Elapsed" in event:
            value = event["Elapsed"]
            require(type(value) in (int, float) and math.isfinite(value) and value >= 0)
        if "Output" in event:
            require(isinstance(event["Output"], str) and "DATA RACE" not in event["Output"])
        name = event.get("Test")
        if name is not None:
            require(name in expected)
            if action == "run":
                require(name not in active)
                active.add(name)
                runs[name] += 1
            elif action == "pass":
                require(name in active)
                active.remove(name)
                passes[name] += 1
            else:
                require(action in {"output", "pause", "cont"})
        else:
            require(action in {"start", "output", "pass"})
            if action == "start":
                starts += 1
                require(starts == 1)
            elif action == "pass":
                completed += 1
        safe = {key: event[key] for key in ("Action", "Package", "Test", "Elapsed") if key in event}
        if "Output" in event:
            safe["output_sha256"] = hashlib.sha256(event["Output"].encode()).hexdigest()
        sanitized.append(safe)
    require(starts == completed == 1 and not active and runs == passes)
    require(set(runs) == expected and set(runs.values()) == {10})
    return {"distinct_names": 140, "executions": 1400, "skip": 0, "package_pass": 1}, sanitized


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("stdout")
    parser.add_argument("--exit-code", required=True)
    parser.add_argument("--version", required=True)
    args = parser.parse_args()
    try:
        require(Path(args.exit_code).read_text(encoding="ascii").strip() == "0")
        require(Path(args.version).read_text(encoding="ascii").strip() == VERSION)
        expected = json.loads(Path(__file__).with_name("expected-tests.json").read_text(encoding="utf-8"))
        summary, _ = audit_events(parse_stdout(Path(args.stdout).read_bytes()), expected)
        print(json.dumps(summary))
        return 0
    except Exception:
        print("Evidence rejected; raw diagnostics withheld.")
        return 2


if __name__ == "__main__":
    raise SystemExit(main())
