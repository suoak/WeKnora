import unittest
import json
from pathlib import Path
import re
from verify_go_events import verify


class VerifyGoEventsTest(unittest.TestCase):
    def test_complete_execution(self):
        verify([{"Action": "run", "Test": "TestParent"}, {"Action": "pass", "Test": "TestParent"}], {"TestParent"})

    def test_parent_pass_does_not_hide_skipped_child(self):
        with self.assertRaises(ValueError):
            verify([{"Action": "run", "Test": "TestParent"}, {"Action": "skip", "Test": "TestParent/child"}, {"Action": "pass", "Test": "TestParent"}], {"TestParent"})

    def test_empty_selection(self):
        with self.assertRaises(ValueError):
            verify([{"Action": "pass", "Package": "example"}], {"TestParent"})

    def test_pass_requires_run(self):
        with self.assertRaises(ValueError):
            verify([{"Action": "pass", "Test": "TestParent"}], {"TestParent"})

    def test_every_failure_is_fatal(self):
        for action in ("skip", "fail", "build-fail"):
            with self.subTest(action=action), self.assertRaises(ValueError):
                verify([{"Action": action, "Test": "TestOther"}], {"TestParent"})

    def test_empty_manifest(self):
        with self.assertRaises(ValueError):
            verify([], set())

    def test_hardening_manifest_covers_every_scope_counterexample(self):
        root = Path(__file__).resolve().parents[2]
        package = root / "internal/businessdata"
        files = list(package.glob("source_scope*test.go")) + [package / "pg_admin_access_hardening_test.go", package / "pg_access_hardening_integration_test.go"]
        declared = set(re.findall(r"func (Test\w+)\(", "".join(path.read_text() for path in files)))
        required = json.loads((root / "tests/ci/businessdata-required.json").read_text())
        self.assertEqual(declared, set(required["hardening"]))
        for group in ("pg", "pg_race"):
            self.assertLessEqual(declared, set(required[group]))


if __name__ == "__main__":
    unittest.main()
