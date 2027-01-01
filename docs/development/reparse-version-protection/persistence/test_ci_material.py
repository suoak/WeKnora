"""Offline contract tests; subprocess diagnostics and credentials are synthetic."""
import contextlib
import io
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest import mock

import run_ci


class GateContracts(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        document = self.root / run_ci.DOC
        document.mkdir(parents=True)
        self.names = json.loads(Path(__file__).with_name("expected-tests.json").read_text())
        (document / "expected-tests.json").write_text(json.dumps(self.names))
        self.events = [{"Package": run_ci.audit.PACKAGE, "Action": "start"}]
        self.events += [{"Package": run_ci.audit.PACKAGE, "Action": action, "Test": name}
                        for name in self.names for _ in range(10) for action in ("run", "pass")]
        self.events.append({"Package": run_ci.audit.PACKAGE, "Action": "pass"})
        self.calls = []
        self.version = run_ci.audit.VERSION + "\n"
        self.test_code = self.version_code = self.vet_code = self.build_code = 0
        self.diagnostics = "go: downloading example.invalid/synthetic v0.0.1\nPRIVATE_SENTINEL\n"
        self.body = None

    def execute(self, args, **options):
        name = args[1]
        self.calls.append(name)
        if name == "version":
            body, code = self.version.encode(), self.version_code
        elif name == "test":
            body = self.body if self.body is not None else b"".join((json.dumps(e) + "\n").encode() for e in self.events)
            code = self.test_code
        else:
            body, code = b"", self.vet_code if name == "vet" else self.build_code
        options["stdout"].write(body)
        options["stderr"].write(self.diagnostics.encode())
        return subprocess.CompletedProcess(args, code)

    def run_gate(self, **options):
        captured = io.StringIO()
        with contextlib.redirect_stdout(captured), contextlib.redirect_stderr(captured):
            code = run_ci.run_gate(self.root, self.root / "evidence", execute=self.execute,
                                   identity=lambda _: {"commit": "a" * 40, "parent": run_ci.BASE, "files": []},
                                   host=lambda: "Linux", machine=lambda: "x86_64", **options)
        self.assertEqual(captured.getvalue(), "")
        artifact = self.root / "evidence/artifact"
        combined = b"".join(p.read_bytes() for p in artifact.iterdir())
        self.assertNotIn(b"PRIVATE_SENTINEL", combined)
        self.assertNotIn(b"go: downloading", combined)
        summary = json.loads((artifact / "summary.json").read_text())
        self.assertEqual(summary["code"], code)
        return code, summary

    def test_cold_cache_stderr_is_separate(self):
        code, summary = self.run_gate()
        self.assertEqual(code, 0)
        self.assertEqual(summary["counts"]["executions"], 1400)
        private = self.root / "evidence/private"
        self.assertIn(b"go: downloading", (private / "test.stderr").read_bytes())
        run_ci.audit.parse_stdout((private / "test.stdout").read_bytes())

    def test_nonzero_test_exit_is_preserved(self):
        self.test_code = 17
        code, summary = self.run_gate()
        self.assertEqual(code, 17)
        self.assertEqual(summary["exits"]["test"], 17)
        self.assertNotIn("vet", self.calls)

    def test_nonzero_version_exit_is_preserved(self):
        self.version_code = 19
        code, _ = self.run_gate()
        self.assertEqual(code, 19)
        self.assertNotIn("test", self.calls)

    def test_wrong_version_blocks_tests(self):
        self.version = "go version go1.25.0 linux/amd64\n"
        self.assertEqual(self.run_gate()[0], 2)
        self.assertNotIn("test", self.calls)

    def test_wrong_platform_version_blocks_tests(self):
        self.version = "go version go1.26.0 windows/amd64\n"
        self.assertEqual(self.run_gate()[0], 2)
        self.assertNotIn("test", self.calls)

    def test_bad_json_never_becomes_success(self):
        self.body = b"PRIVATE_SENTINEL not JSON\n"
        self.assertEqual(self.run_gate()[0], 2)

    def test_mixed_stderr_in_stdout_is_rejected(self):
        self.body = b"go: downloading example.invalid/synthetic v0.0.1\n" + b"{}\n"
        self.assertEqual(self.run_gate()[0], 2)

    def test_skip_is_rejected(self):
        self.events[-1:-1] = [{"Package": run_ci.audit.PACKAGE, "Action": "skip", "Test": self.names[0]}]
        self.assertEqual(self.run_gate()[0], 2)

    def test_missing_case_is_rejected(self):
        self.events = [e for e in self.events if e.get("Test") != self.names[0]]
        self.assertEqual(self.run_gate()[0], 2)

    def test_missing_ordinary_case_is_rejected(self):
        ordinary = next(name for name in self.names if not name.startswith("TestPG"))
        self.events = [e for e in self.events if e.get("Test") != ordinary]
        self.assertEqual(self.run_gate()[0], 2)

    def test_missing_occurrence_is_rejected(self):
        del self.events[1:3]
        self.assertEqual(self.run_gate()[0], 2)

    def test_empty_selection_is_rejected(self):
        self.events = [self.events[0], self.events[-1]]
        self.assertEqual(self.run_gate()[0], 2)

    def test_blank_record_is_rejected(self):
        self.body = b"\n"
        self.assertEqual(self.run_gate()[0], 2)

    def test_duplicate_keys_and_nonfinite_json_are_rejected(self):
        for data in (b'{"Action":"fail","Action":"pass"}\n', b'{"Elapsed":NaN}\n', b'[]\n', b'\xff\n'):
            with self.assertRaises(Exception):
                run_ci.audit.parse_stdout(data)

    def test_nonzero_vet_exit_is_preserved(self):
        self.vet_code = 23
        self.assertEqual(self.run_gate()[0], 23)
        self.assertNotIn("build", self.calls)

    def test_nonzero_build_exit_is_preserved(self):
        self.build_code = 29
        self.assertEqual(self.run_gate()[0], 29)

    def test_raw_output_is_hashed_not_published(self):
        self.events.insert(1, {"Package": run_ci.audit.PACKAGE, "Action": "output", "Output": "PRIVATE_SENTINEL"})
        self.assertEqual(self.run_gate()[0], 0)

    def test_compile_failure_without_package_is_rejected(self):
        self.events.insert(1, {"Action": "build-fail"})
        self.assertEqual(self.run_gate()[0], 2)

    def test_cli_rejects_unapproved_evidence_directory_without_writing(self):
        target = self.root / "outside"
        with mock.patch.dict(run_ci.os.environ, {"RUNNER_TEMP": str(self.root)}), mock.patch.object(run_ci.sys, "argv", ["run_ci.py", str(target)]), contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(run_ci.main(), 2)
        self.assertFalse(target.exists())

    def test_auditor_cli_checks_exit_and_version_without_echoing_input(self):
        stdout, exit_file, version_file = (self.root / name for name in ("stdout", "exit", "version"))
        stdout.write_bytes(b"".join((json.dumps(e) + "\n").encode() for e in self.events))
        for code, version, accepted in (("0", run_ci.audit.VERSION, True), ("17", run_ci.audit.VERSION, False), ("0", "PRIVATE_SENTINEL", False)):
            exit_file.write_text(code)
            version_file.write_text(version)
            process = subprocess.run([run_ci.sys.executable, str(Path(__file__).with_name("audit-pg-log.py")), str(stdout), "--exit-code", str(exit_file), "--version", str(version_file)], capture_output=True)
            self.assertEqual(process.returncode == 0, accepted)
            self.assertNotIn(b"PRIVATE_SENTINEL", process.stdout + process.stderr)


if __name__ == "__main__":
    unittest.main()
