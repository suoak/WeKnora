"""Require actual PASS for every native scalar test, never accept SKIP."""
import json
import sys

NATIVE = {
    "TestPortalLexicalScalarNativeSignedIDsAndActualPrivateGuards",
    "TestPortalLexicalScalarNativeExactCapAndOverflowRetainWholeScope",
    "TestPortalLexicalScalarNativeNextCallSeesCommittedChangesWithoutCache",
}


def verify(events):
    outcomes = {}
    for event in events:
        if event.get("Test") in NATIVE and event.get("Action") in {"pass", "fail", "skip"}:
            outcomes[event["Test"]] = event["Action"]
    if set(outcomes) != NATIVE or any(value != "pass" for value in outcomes.values()):
        raise ValueError("all three native PostgreSQL tests must actually PASS")
    return {"native_pg_passed": len(outcomes), "native_pg_skipped": 0}


if __name__ == "__main__":
    with open(sys.argv[1], encoding="utf-8") as source:
        print(json.dumps(verify(json.loads(line) for line in source if line.strip())))
