"""Require actual passing roots/subtests and zero skips; no payload parsing."""
import json
from pathlib import Path
import sys

EXPECTED = json.loads(Path(__file__).with_name("expected.json").read_text(encoding="utf-8"))


def verify(events):
    assert events and all(e.get("Package") == EXPECTED["package"] for e in events)
    assert not any(e.get("Action") in {"skip", "fail"} for e in events), "skip/failure is never acceptance"
    roots = set(EXPECTED["root_tests"])
    executed = {e["Test"] for e in events if e.get("Action") == "run" and "/" not in e.get("Test", "/")}
    passed = {e["Test"] for e in events if e.get("Action") == "pass" and "Test" in e}
    assert executed == roots, "actual root execution differs from frozen reviewed list"
    assert roots <= passed, "root missing or not passed"
    assert set(EXPECTED["required_subtests"]) <= passed, "required protocol/security case missing"
    assert all(name.split("/")[0] in roots for name in passed)
    normal = {n for n in passed if n.startswith("TestPersonalTransportMatrixTwoConcurrentFirstCalls/")}
    cancel = {n for n in passed if n.startswith("TestPersonalTransportMatrixCancellationKeyCollision/")}
    assert len(normal) == 24 and len(cancel) == 2, "original control matrix was changed or reduced"
    package = [e for e in events if e.get("Action") == "pass" and "Test" not in e]
    assert len(package) == 1 and package[0].get("Elapsed", 999) <= EXPECTED["runtime_limit_seconds"]
    assert any("PROBE_BODY_TOTAL" in e.get("Output", "") for e in events)
    return {"root_tests_passed": len(roots), "required_subtests_passed": len(EXPECTED["required_subtests"]),
            "original_normal_control_passed": 24, "original_cancel_control_passed": 2,
            "skip_count": 0, "package_seconds": package[0]["Elapsed"],
            "credential_free_synthetic_only": True, "production_timeout_cause_proven": False,
            "app_shutdown_close_wired": False, "session_alias_is_registered_map_key": False}


if __name__ == "__main__":
    with open(sys.argv[1], encoding="utf-8") as source:
        result = verify([json.loads(line) for line in source if line.strip()])
    print(json.dumps(result, sort_keys=True))
