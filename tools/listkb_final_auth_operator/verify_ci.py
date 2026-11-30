"""Verify actual synthetic execution and one deliberate live skip, never live success."""
import json
from pathlib import Path
import sys

EXPECTED = json.loads(Path(__file__).with_name("expected.json").read_text(encoding="utf-8"))


def verify_events(events, group):
    roots = set(EXPECTED["roots"][group])
    skip = {EXPECTED["live_skip"]} if group == "router" else set()
    assert events and not any(e.get("Action") in {"fail", "build-fail"} for e in events)
    run = {e["Test"] for e in events if e.get("Action") == "run" and "/" not in e.get("Test", "/")}
    passed = {e["Test"] for e in events if e.get("Action") == "pass" and "Test" in e}
    skipped = {e["Test"] for e in events if e.get("Action") == "skip" and "Test" in e}
    assert run == roots and roots - skip <= passed and skipped == skip
    assert all(n.split("/")[0] in roots for n in passed | skipped)
    assert set(EXPECTED["required_subtests"][group]) <= passed
    packages = [e for e in events if e.get("Action") == "pass" and "Test" not in e]
    assert len(packages) == 1 and packages[0].get("Elapsed", 999) <= EXPECTED["runtime_seconds_limit"]
    if group == "router":
        assert any(EXPECTED["live_skip_message"] in e.get("Output", "") for e in events)
        pool = [n for n in passed if n.startswith("TestListKBFinalAuthPoolMatchesMain/")]
        assert len(pool) == 6
    if group == "behavior":
        assert len([n for n in passed if n.startswith("TestOriginalOverlaySameOutcomeAndCalls/")]) == 66
        assert len([n for n in passed if n.startswith("TestAnnotationMismatchDistinctFromFreshAuthorizeAndBase/")]) == 6
    return {"required_roots_passed": len(roots - skip), "deliberate_live_skips": len(skip),
            "required_subtests_passed": len(EXPECTED["required_subtests"][group]), "seconds": packages[0]["Elapsed"]}


def json_objects(raw):
    decoder = json.JSONDecoder()
    result = []
    while raw.strip():
        raw = raw.lstrip()
        value, end = decoder.raw_decode(raw)
        result.append(value)
        raw = raw[end:]
    return result


def verify_default(packages):
    required = {"router": {"listkb_final_auth_operator_test.go", "listkb_final_auth_summary_test.go", "listkb_final_auth_pure_test.go"},
                "service": {"portal_final_auth_readonly_binding.go"},
                "access": {"phase3_final_auth_operator_test.go"}}
    checked = set()
    for pkg in packages:
        name = pkg["ImportPath"].rsplit("/", 1)[-1]
        if name not in required:
            continue
        compiled = set(pkg.get("GoFiles", []) + pkg.get("TestGoFiles", []) + pkg.get("XTestGoFiles", []))
        assert not (compiled & required[name])
        assert required[name] <= set(pkg.get("IgnoredGoFiles", []))
        checked.add(name)
    assert checked == set(required)
    return True


if __name__ == "__main__":
    proof = Path(sys.argv[1])
    summaries = {}
    for group in ["behavior", "access", "router"]:
        events = [json.loads(line) for line in (proof / (group + "-tests.jsonl")).read_text().splitlines() if line.strip()]
        summaries[group] = verify_events(events, group)
    verify_default(json_objects((proof / "default-packages.json").read_text()))
    print(json.dumps({"synthetic": summaries, "default_exclusion_verified": True,
                      "live_operator_executed": False, "model_db_credentials_or_hold_actions": 0}, indent=2))
