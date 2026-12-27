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

    def test_required_child_needs_its_own_run_and_pass(self):
        parent = [{"Action": "run", "Test": "TestParent"}, {"Action": "pass", "Test": "TestParent"}]
        required = {"TestParent", "TestParent/child"}
        with self.assertRaises(ValueError):
            verify(parent, required)
        with self.assertRaises(ValueError):
            verify(parent + [{"Action": "pass", "Test": "TestParent/child"}], required)
        verify(parent + [{"Action": "run", "Test": "TestParent/child"},
                         {"Action": "pass", "Test": "TestParent/child"}], required)

    def test_hardening_manifest_covers_every_scope_counterexample(self):
        root = Path(__file__).resolve().parents[2]
        package = root / "internal/businessdata"
        files = list(package.glob("source_scope*test.go")) + [package / "pg_admin_access_hardening_test.go", package / "pg_access_hardening_integration_test.go"]
        declared = set(re.findall(r"func (Test\w+)\(", "".join(path.read_text() for path in files)))
        required = json.loads((root / "tests/ci/businessdata-required.json").read_text())
        self.assertEqual(declared, {name.split("/", 1)[0] for name in required["hardening"]})
        for group in ("pg", "pg_race"):
            self.assertLessEqual(declared, {name.split("/", 1)[0] for name in required[group]})

    def test_full_key_and_application_paths_cannot_be_omitted(self):
        root = Path(__file__).resolve().parents[2]
        required = json.loads((root / "tests/ci/businessdata-required.json").read_text())
        keys = {
            "root": ("version", "binding", "evidence_sha256", "tables"),
            "binding": ("source_id", "host", "database", "tls_mode", "credential_key_id", "server_uuid",
                        "port", "config_version", "catalog_version", "credential_version"),
            "table": ("table_id", "physical_name", "fields"),
        }
        exact = {"TestTrustedSourceScopeFileExactKeyContract", "TestTrustedSourceScopeFileRequiredKeys"}
        for level, members in keys.items():
            for member in members:
                for mutation in ("replace", "dual_before", "dual_after"):
                    exact.add("TestTrustedSourceScopeFileExactKeyContract/" + level + "/" + member + "/" + mutation)
        for level, members in dict(keys, last_table=keys["table"]).items():
            for member in members:
                exact.add("TestTrustedSourceScopeFileRequiredKeys/" + level + "/" + member)
        for name in ("dynamic_fields", "invalid_logical_field", "invalid_version"):
            exact.add("TestTrustedSourceScopeFileRequiredKeys/" + name)
        for group in ("pg", "pg_race", "hardening", "hardening_pure"):
            self.assertLessEqual(exact, set(required[group]))
        for group in ("pg", "pg_race", "hardening"):
            self.assertLessEqual({"TestPGTrustedSourceScopeApprovedFileRuntimeAndRevocation/" + name
                                  for name in ("enabled_without_approval", "resolver_port", "resolver_database", "resolver_tls")},
                                 set(required[group]))
        top = "TestUnapprovedPersonalPostgresApplication"
        self.assertEqual({top} | {top + "/" + name for name in (
            "discovery", "list_data_tables", "get_data_table_schema", "query_business_data",
            "knowledge_allowed", "knowledge_denied", "history_and_revoke")}, set(required["application_pg"]))


if __name__ == "__main__":
    unittest.main()
