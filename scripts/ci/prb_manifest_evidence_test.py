import json
import pathlib
import tempfile
import unittest

from prb_manifest_evidence import REQUIRED, collect


class EvidenceContract(unittest.TestCase):
    def exercise(self, mutate=None, absent=(), versions="170006|0.8.0|0.22.2\n"):
        with tempfile.TemporaryDirectory() as directory:
            root = pathlib.Path(directory)
            raw, out = root / "raw", root / "out"
            raw.mkdir()
            if versions is not None:
                (raw / "versions.txt").write_text(versions)
            for suite, names in REQUIRED.items():
                if suite in absent:
                    continue
                events = [{"Action": "pass", "Package": suite, "Test": name} for name in names]
                events += [{"Action": "output", "Output": "NEVER_PUBLISH_DSN_SENTINEL"}, {"Action": "pass", "Package": suite}]
                if mutate:
                    mutate(suite, events)
                (raw / (suite + ".jsonl")).write_text("".join(json.dumps(e) + "\n" for e in events))
            result = collect("a" * 40, raw, out)
            summary = json.loads((out / "test-summary.json").read_text())
            if result:
                self.assertEqual(summary["extension_versions"], {
                    "server_version_num": "170006", "vector": "0.8.0", "pg_search": "0.22.2"})
            for suite in absent:
                self.assertEqual(sorted(REQUIRED[suite]), summary["suites"][suite]["missing"])
                self.assertFalse(summary["suites"][suite]["package_pass"])
            if absent:
                self.assertTrue(summary["suites"]["repository"]["package_pass"])
            for path in out.iterdir():
                self.assertNotIn("NEVER_PUBLISH_DSN_SENTINEL", path.read_text())
            return result

    def test_complete_pass_and_output_redaction(self):
        self.assertTrue(self.exercise())

    def test_missing_test_is_failure(self):
        self.assertFalse(self.exercise(lambda suite, events: events.pop(0) if suite == "repository" else None))

    def test_native_results_survive_but_never_replace_extension_results(self):
        for absent in [("repository_extensions", "router"), ("repository_extensions",), ("router",), ("router_native",)]:
            with self.subTest(absent=absent):
                self.assertFalse(self.exercise(absent=absent))

    def test_version_evidence_is_mandatory(self):
        for value in (None, "", "160001|0.8.0|0.22.2", "170001||0.22.2", "170001|0.8.0|",
                      "170001|0.8.0|0.22.2\nNEVER_PUBLISH_DSN_SENTINEL"):
            with self.subTest(value=value):
                self.assertFalse(self.exercise(versions=value))

    def test_each_extension_probe_and_http_are_mandatory(self):
        names = ["TestPRBManifestPostgresExtensionCapabilities/" + probe
                 for probe in ("halfvec", "bm25", "chinese_lindera")]
        names += ["TestPRBManifestPostgresOrdinaryPreTopK/" + mode for mode in ("keywords", "vector")]
        names.append("TestPRBManifestPostgresAuthenticatedHTTPAndRace")
        for name in names:
            self.assertIn(name, REQUIRED["router" if "HTTP" in name else "repository_extensions"])

            def remove_mode(suite, events):
                events[:] = [e for e in events if e.get("Test") != name]

            self.assertFalse(self.exercise(remove_mode))

    def test_skip_is_failure(self):
        self.assertFalse(self.exercise(lambda suite, events: events.append({"Action": "skip", "Test": "unrelated"}) if suite == "access" else None))

    def test_failed_test_is_failure(self):
        self.assertFalse(self.exercise(lambda suite, events: events.append({"Action": "fail"}) if suite == "router" else None))

    def test_missing_package_pass_is_failure(self):
        self.assertFalse(self.exercise(lambda suite, events: events.pop() if suite == "service" else None))

    def test_duplicate_required_pass_is_failure(self):
        self.assertFalse(self.exercise(lambda suite, events: events.append(dict(events[0])) if suite == "guard" else None))


if __name__ == "__main__":
    unittest.main()
