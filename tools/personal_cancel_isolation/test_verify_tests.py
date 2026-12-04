"""Test acceptance rejects missing execution, skips and altered control coverage."""
import copy
import unittest
from verify_tests import EXPECTED, verify


def passing_fixture():
    events = []
    for name in EXPECTED["root_tests"]:
        events += [{"Action": "run", "Test": name}, {"Action": "pass", "Test": name}]
    events += [{"Action": "pass", "Test": name} for name in EXPECTED["required_subtests"]]
    events += [{"Action": "output", "Output": "PROBE_BODY_TOTAL numeric-only\n"},
               {"Action": "pass", "Elapsed": 1.0}]
    return [dict(e, Package=EXPECTED["package"]) for e in events]


class AcceptanceTests(unittest.TestCase):
    def test_complete_synthetic_events_accepted(self):
        self.assertEqual(verify(passing_fixture())["skip_count"], 0)

    def test_missing_execution_rejected(self):
        with self.assertRaises(AssertionError):
            verify([e for e in passing_fixture() if e.get("Action") != "run"])

    def test_skip_or_failure_rejected(self):
        for action in ["skip", "fail"]:
            with self.subTest(action=action), self.assertRaises(AssertionError):
                verify(passing_fixture() + [{"Package": EXPECTED["package"], "Action": action}])

    def test_missing_subtest_rejected(self):
        removed = EXPECTED["required_subtests"][0]
        with self.assertRaises(AssertionError):
            verify([e for e in passing_fixture() if e.get("Test") != removed])

    def test_runtime_over_budget_rejected(self):
        events = copy.deepcopy(passing_fixture())
        events[-1]["Elapsed"] = 61
        with self.assertRaises(AssertionError):
            verify(events)


if __name__ == "__main__":
    unittest.main()
