"""Offline gate for the disposable synthetic transaction probe. No network/DB."""

import argparse
import hashlib
import json
from pathlib import Path


def audit(manifest, events):
    status = {}
    failed = []
    for event in events:
        action = event.get("Action")
        if action in ("pass", "fail", "skip"):
            key = (event.get("Package"), event.get("Test", ""))
            status[key] = action
            if action == "fail":
                failed.append(key)
    missing = []
    for required in manifest["required_tests"]:
        key = (required["package"], required["name"])
        if status.get(key) != "pass":
            missing.append(key)
    for required in manifest["required_gate_subcases"]:
        key = (required["package"], required["name"])
        if status.get(key) != "pass":
            missing.append(key)
    for required in manifest["required_owner_subcases"]:
        key = (required["package"], required["name"])
        if status.get(key) != "pass":
            missing.append(key)
    package = "github.com/Tencent/WeKnora/internal/application/access"
    parent = "TestTxFinalRebindRetainsAllGInterleavingDenials"
    for subcase in manifest["required_g_subcases"]:
        key = (package, parent + "/" + subcase)
        if status.get(key) != "pass":
            missing.append(key)
    source_package = "github.com/Tencent/WeKnora/internal/application/service"
    source_subcases = ["fixed", "dynamic_all"] + manifest["required_source_subcases"]
    for name in source_subcases:
        key = (source_package, "TestPortalTxFinalPostgresCompletePublishedSourceProof/" + name)
        if status.get(key) != "pass":
            missing.append(key)
    required_packages = {item["package"] for item in manifest["required_tests"]}
    for package in required_packages:
        if status.get((package, "")) != "pass":
            missing.append((package, "<package>"))
    return {
        "passed": not missing and not failed,
        "required_top_level": len(manifest["required_tests"]),
        "required_gate_subcases": len(manifest["required_gate_subcases"]),
        "required_owner_subcases": len(manifest["required_owner_subcases"]),
        "missing_or_not_passed": missing,
        "failures": failed,
        "qualification": "transaction-foundation-only; original fresh fence mandatory",
        "sql_or_performance_qualification": False,
        "publisher_parser_model_execution_claim": False,
        "source_negative_scope": "original_root_graph_only",
        "transaction_bound_source_negatives_qualified": False,
    }


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--manifest", type=Path, required=True)
    parser.add_argument("--events", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    manifest = json.loads(args.manifest.read_text(encoding="utf-8"))
    events = []
    malformed = 0
    exists = args.events.is_file()
    lines = args.events.read_text(encoding="utf-8").splitlines() if exists else []
    for line in lines:
        try:
            events.append(json.loads(line))
        except json.JSONDecodeError:
            malformed += 1
    result = audit(manifest, events)
    result["malformed_lines"] = malformed
    result["events_sha256"] = hashlib.sha256(args.events.read_bytes()).hexdigest() if exists else None
    result["events_present"] = exists
    result["manifest_sha256"] = hashlib.sha256(args.manifest.read_bytes()).hexdigest()
    result["passed"] = result["passed"] and malformed == 0 and exists
    args.output.write_text(json.dumps(result, indent=2) + "\n", encoding="utf-8")
    raise SystemExit(0 if result["passed"] else 1)


if __name__ == "__main__":
    main()
