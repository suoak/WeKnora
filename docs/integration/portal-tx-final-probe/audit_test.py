import json
import unittest
from pathlib import Path

from audit import audit


class FrozenProofAuditTests(unittest.TestCase):
    def setUp(self):
        self.manifest = json.loads(Path(__file__).with_name("required-tests.json").read_text())
        self.events = [dict(Action="pass", Package=r["package"], Test=r["name"])
                       for r in self.manifest["required_tests"]]
        self.events += [dict(Action="pass", Package=r["package"], Test=r["name"])
                        for r in self.manifest["required_gate_subcases"]]
        self.events += [dict(Action="pass", Package=r["package"], Test=r["name"])
                        for r in self.manifest["required_owner_subcases"]]
        self.events += [dict(Action="pass", Package=p)
                        for p in {r["package"] for r in self.manifest["required_tests"]}]
        self.events += [dict(Action="pass", Package="github.com/Tencent/WeKnora/internal/application/access",
                             Test="TestTxFinalRebindRetainsAllGInterleavingDenials/" + name)
                        for name in self.manifest["required_g_subcases"]]
        self.events += [dict(Action="pass", Package="github.com/Tencent/WeKnora/internal/application/service",
                             Test="TestPortalTxFinalPostgresCompletePublishedSourceProof/" + mode)
                        for mode in ["fixed", "dynamic_all"] + self.manifest["required_source_subcases"]]

    def test_all_required_synthetic_events(self):
        self.assertTrue(audit(self.manifest, self.events)["passed"])

    def test_required_pg_skip_is_not_success(self):
        event = next(e for e in self.events if "CompletePublishedSourceProof" in e.get("Test", ""))
        event["Action"] = "skip"
        self.assertFalse(audit(self.manifest, self.events)["passed"])

    def test_lost_g_denial_is_not_success(self):
        events = [e for e in self.events if not e.get("Test", "").endswith("fixed/key-revoke")]
        self.assertFalse(audit(self.manifest, events)["passed"])

    def test_any_failed_subcase_preserves_failure(self):
        self.events.append(dict(Action="fail", Package="synthetic", Test="additional-failure"))
        self.assertFalse(audit(self.manifest, self.events)["passed"])

    def test_missing_source_receipt_negative_control_fails(self):
        events = [e for e in self.events if not e.get("Test", "").endswith("fixed/receipt-staging")]
        self.assertFalse(audit(self.manifest, events)["passed"])

    def test_missing_typed_nil_guard_case_fails(self):
        events = [e for e in self.events if not e.get("Test", "").endswith("/typed_nil_original_base")]
        self.assertFalse(audit(self.manifest, events)["passed"])

    def test_missing_actual_transaction_owner_negative_fails(self):
        events = [e for e in self.events if not e.get("Test", "").endswith("/different_transaction_rejected")]
        self.assertFalse(audit(self.manifest, events)["passed"])


if __name__ == "__main__":
    unittest.main()
