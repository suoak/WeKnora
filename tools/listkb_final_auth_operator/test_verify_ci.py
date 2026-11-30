import copy
import unittest
from verify_ci import EXPECTED, verify_events, verify_default


def passing(group):
    roots = EXPECTED["roots"][group]
    events = []
    for name in roots:
        state = "skip" if group == "router" and name == EXPECTED["live_skip"] else "pass"
        events += [{"Action": "run", "Test": name}, {"Action": state, "Test": name}]
    names = list(EXPECTED["required_subtests"][group])
    if group == "router":
        names += ["TestListKBFinalAuthPoolMatchesMain/" + str(i) for i in range(6)]
        events += [{"Action": "output", "Output": EXPECTED["live_skip_message"]}]
    events += [{"Action": "pass", "Test": n} for n in names]
    return events + [{"Action": "pass", "Elapsed": 1.0}]


class ActualExecutionVerifierTests(unittest.TestCase):
    def test_all_mandatory_groups(self):
        for group in EXPECTED["roots"]:
            self.assertGreater(verify_events(passing(group), group)["required_roots_passed"], 0)

    def test_absent_execution_or_required_case_rejected(self):
        for group in EXPECTED["roots"]:
            with self.assertRaises(AssertionError):
                verify_events([e for e in passing(group) if e.get("Action") != "run"], group)
        events = passing("behavior")
        missing = EXPECTED["required_subtests"]["behavior"][0]
        with self.assertRaises(AssertionError):
            verify_events([e for e in events if e.get("Test") != missing], "behavior")

    def test_skip_or_overbudget_cannot_pass(self):
        events = passing("access")
        events[-1]["Elapsed"] = 61
        with self.assertRaises(AssertionError):
            verify_events(events, "access")
        with self.assertRaises(AssertionError):
            verify_events(passing("access") + [{"Action": "skip", "Test": EXPECTED["roots"]["access"][0]}], "access")

    def test_live_not_executed_in_ci(self):
        events = passing("router")
        for event in events:
            if event.get("Test") == EXPECTED["live_skip"] and event["Action"] == "skip":
                event["Action"] = "pass"
        with self.assertRaises(AssertionError):
            verify_events(events, "router")

    def test_default_compiled_helper_rejected(self):
        with self.assertRaises(AssertionError):
            verify_default([{"ImportPath": "synthetic/router", "GoFiles": ["listkb_final_auth_operator_test.go"]}])
