import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest
from unittest import mock

import verify_ci as verifier


class SourceBoundaryTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.temp = tempfile.TemporaryDirectory(prefix="validation-source-negative-")
        cls.base = Path(cls.temp.name).resolve()
        cls.manifest = Path(__file__).resolve().parent / "manifest.json"
        cls.pristine = cls.base / "pristine"
        cls.pristine.mkdir()
        verifier.materialize(cls.manifest, verifier.TARGETS[0], cls.pristine)

    @classmethod
    def tearDownClass(cls):
        cls.temp.cleanup()

    def setUp(self):
        self.case = Path(tempfile.mkdtemp(prefix="case-", dir=str(self.base))).resolve()
        self.root = self.case / "source"
        shutil.copytree(self.pristine, self.root)
        self.evidence = self.case / "evidence"
        self.evidence.mkdir()

    def check(self):
        return verifier.preflight(self.root, verifier.TARGETS[0], self.evidence)

    def test_plain_sources_restore_without_history(self):
        for commit in verifier.TARGETS:
            with self.subTest(commit=commit):
                root = self.case / commit
                root.mkdir()
                result = verifier.materialize(self.manifest, commit, root)
                self.assertEqual(result["label"], commit)
                self.assertFalse((root / ".git/objects/info/alternates").exists())
                self.assertIn("go.mod", result["files"])
                self.assertIn("go.sum", result["files"])

    def test_clean_source_and_external_empty_evidence(self):
        self.assertEqual(self.check()["untracked"], 0)
        self.assertEqual(list(self.evidence.iterdir()), [])

    def test_untracked_ignored_hidden_and_workspace_injection(self):
        for path in ("internal/reparseversion/extra_test.go", "internal/reparseversion/.hidden.go", "go.work"):
            with self.subTest(path=path):
                extra = self.root / path
                extra.write_text("injected", encoding="utf-8")
                (self.root / ".git/info/exclude").write_text(path + "\n", encoding="utf-8")
                with self.assertRaisesRegex(ValueError, "untracked"):
                    self.check()
                extra.unlink()

    def test_modules_and_package_worktree_bytes(self):
        for path in ("go.mod", "go.sum", "internal/reparseversion/version.go"):
            with self.subTest(path=path):
                target = self.root / path
                old = target.read_bytes()
                target.write_bytes(old + b"\n// injected\n")
                with self.assertRaisesRegex(ValueError, "worktree"):
                    self.check()
                target.write_bytes(old)

    def test_staged_module_and_extra_source(self):
        for path in ("go.mod", "go.sum", "internal/reparseversion/extra.go", "outside.txt"):
            with self.subTest(path=path):
                target = self.root / path
                target.write_bytes(b"injected")
                verifier.git(self.root, "add", "--", path)
                with self.assertRaisesRegex(ValueError, "staged"):
                    self.check()
                if path not in verifier.load_manifest(self.manifest)["targets"][verifier.TARGETS[0]]["files"]:
                    verifier.git(self.root, "update-index", "--force-remove", "--", path)
                    target.unlink()
                else:
                    oid = verifier.load_manifest(self.manifest)["targets"][verifier.TARGETS[0]]["files"][path]["blob_oid"]
                    target.write_bytes(verifier.git(self.root, "cat-file", "blob", oid))
                    verifier.git(self.root, "add", "--", path)

    def test_evidence_inside_missing_nonempty_relative_and_noncanonical(self):
        inside = self.root / "evidence"
        inside.mkdir()
        for evidence in (inside, self.case / "missing", Path("relative"), self.evidence / ".." / "evidence"):
            with self.subTest(path=str(evidence)):
                with self.assertRaises(ValueError):
                    verifier.preflight(self.root, verifier.TARGETS[0], evidence)
        (self.evidence / "existing.log").write_text("old", encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "empty"):
            self.check()

    def test_symlink_boundary_is_rejected(self):
        # Portable boundary unit test; actual Linux symlink integration is pending.
        with mock.patch.object(Path, "is_symlink", return_value=True):
            with self.assertRaisesRegex(ValueError, "real existing"):
                self.check()

    def test_wrong_label_and_tampered_source(self):
        with self.assertRaisesRegex(ValueError, "source tree mismatch"):
            verifier.preflight(self.root, verifier.TARGETS[1], self.evidence)
        payload = self.case / "payload"
        shutil.copytree(self.manifest.parent, payload)
        source = payload / "sources" / verifier.TARGETS[0] / "internal/reparseversion/version.go"
        source.write_bytes(source.read_bytes() + b"corrupt")
        restored = self.case / "bad-restored"
        restored.mkdir()
        with self.assertRaisesRegex(ValueError, "payload source hash"):
            verifier.materialize(payload / "manifest.json", verifier.TARGETS[0], restored)

class NamedAuditTests(unittest.TestCase):
    def test_exact_names_no_skip_and_count10(self):
        manifest = Path(__file__).resolve().parent / "manifest.json"
        targets = verifier.load_manifest(manifest)["targets"]
        with tempfile.TemporaryDirectory(prefix="validation-audit-negative-") as temp:
            log = Path(temp) / "race.jsonl"
            for commit in verifier.TARGETS:
                tests = targets[commit]["tests"]
                events = [{"Action": "start", "Package": verifier.PACKAGE},
                          {"Action": "output", "Package": verifier.PACKAGE, "Output": "-test.shuffle 123\n"}]
                for _ in range(10):
                    for name in tests:
                        events.extend({"Action": action, "Package": verifier.PACKAGE, "Test": name}
                                      for action in ("run", "pass"))
                events.append({"Action": "pass", "Package": verifier.PACKAGE})

                def write(rows):
                    log.write_text("\n".join(json.dumps(row) for row in rows) + "\n", encoding="utf-8")

                write(events)
                self.assertEqual(verifier.audit(manifest, commit, log)["executions"], 10 * len(tests))
                cases = {
                    "skip": events + [{"Action": "skip", "Package": verifier.PACKAGE, "Test": tests[0]}],
                    "fail": events + [{"Action": "fail", "Package": verifier.PACKAGE}],
                    "unknown_name": events + [{"Action": "pass", "Package": verifier.PACKAGE, "Test": "TestForeign"}],
                    "missing_name": [row for row in events if row.get("Test") != tests[0]],
                    "missing_pass": events[:3] + events[4:],
                    "missing_seed": events[:1] + events[2:],
                    "missing_start": events[1:],
                    "unknown_action": events + [{"Action": "foreign", "Package": verifier.PACKAGE}],
                    "extra_package": events + [{"Action": "pass", "Package": "foreign"}],
                    "duplicate_package_pass": events + [events[-1]],
                    "absent_package": [{k: v for k, v in row.items() if k != "Package"} if i == 0 else row for i, row in enumerate(events)],
                    "import_path": events + [{"Action": "output", "Package": verifier.PACKAGE, "ImportPath": "foreign"}],
                    "near_miss_shuffle": [dict(row, Output="-testXshuffle 123\n") if "Output" in row else row for row in events],
                    "prefixed_shuffle": [dict(row, Output="prefix-test.shuffle 123\n") if "Output" in row else row for row in events],
                    "suffixed_package": events + [{"Action": "output", "Package": verifier.PACKAGE + "/foreign"}],
                }
                for name, rows in cases.items():
                    with self.subTest(commit=commit, negative=name):
                        write(rows)
                        with self.assertRaises(ValueError):
                            verifier.audit(manifest, commit, log)


class PipelineExitTests(unittest.TestCase):
    def test_primary_exit_status_is_preserved(self):
        bash = os.environ.get("BASH_EXE") or shutil.which("bash")
        self.assertTrue(bash, "an existing bash executable is required")
        wrapper = Path(__file__).resolve().parent.parent / "verify-linux.sh"
        text = wrapper.read_text(encoding="utf-8")
        start = text.index("run_check() {")
        end = text.index("\n}\n", start) + 3
        function = text[start:end]
        with tempfile.TemporaryDirectory(prefix="pipeline-negative-") as directory:
            for primary, logging, expected in ((7, 9, 7), (7, 0, 7), (0, 9, 9), (0, 0, 0)):
                with self.subTest(primary=primary, logging=logging):
                    script = "set -euo pipefail\n" + function + "\n"
                    script += 'tee() { cat > "$1"; return ' + str(logging) + '; }\n'
                    script += "if run_check result bash -c 'exit " + str(primary) + "'; then result=0; else result=$?; fi\n"
                    script += 'test "$result" = ' + str(expected) + '\n'
                    env = dict(os.environ, EVIDENCE_DIR=Path(directory).resolve().as_posix())
                    subprocess.run([bash, "-c", script], env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, check=True)


if __name__ == "__main__":
    unittest.main(verbosity=2)
