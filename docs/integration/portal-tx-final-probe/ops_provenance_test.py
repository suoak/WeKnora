import hashlib
import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from ops_provenance import seal_artifacts, validate_contract, validate_source


class OpsProvenanceTests(unittest.TestCase):
    def setUp(self):
        self.manifest = json.loads(Path(__file__).with_name("required-tests.json").read_text())

    def test_frozen_contract_and_missing_root(self):
        validate_contract(self.manifest)
        self.manifest["required_tests"].pop()
        with self.assertRaises(AssertionError):
            validate_contract(self.manifest)

    def test_lost_g_negative_is_rejected(self):
        self.manifest["required_g_subcases"].pop()
        with self.assertRaises(AssertionError):
            validate_contract(self.manifest)

    def test_lost_review_guard_case_is_rejected(self):
        self.manifest["required_gate_subcases"].pop()
        with self.assertRaises(AssertionError):
            validate_contract(self.manifest)

    def test_lost_transaction_owner_case_is_rejected(self):
        self.manifest["required_owner_subcases"].pop()
        with self.assertRaises(AssertionError):
            validate_contract(self.manifest)

    def test_wrong_event_head_rejected_before_manifest_read(self):
        with patch("ops_provenance.git", return_value=b"a" * 40):
            with self.assertRaises(AssertionError):
                validate_source("a" * 40, "b" * 40)

    def test_protected_hashes_use_git_blob_not_crlf_worktree(self):
        canonical = b"synthetic\n"
        expected = hashlib.sha256(canonical).hexdigest()
        for group in ("protected_production_sources", "protected_foundation_sources"):
            self.manifest[group] = {"synthetic.go": expected}
        raw = json.dumps(self.manifest).encode()

        def local_git(*args):
            if args[0] == "rev-parse":
                return b"a" * 40
            if args[1].endswith("required-tests.json"):
                return raw
            return canonical

        with patch("ops_provenance.git", side_effect=local_git), \
                patch("ops_provenance.subprocess.run"), \
                patch("ops_provenance.Path.read_bytes", side_effect=AssertionError("worktree CRLF must not be read")):
            validate_source("a" * 40, "a" * 40)

    def test_seal_retains_failure_and_hashes_every_file(self):
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory)
            (output / "audit.json").write_text('{"passed":false}')
            with patch("ops_provenance.source_snapshot", return_value={"head": "synthetic", "files": {}}):
                seal_artifacts(output)
            self.assertFalse(json.loads((output / "audit.json").read_text())["passed"])
            entries = dict(line.split("  ", 1)[::-1] for line in (output / "SHA256SUMS").read_text().splitlines())
            self.assertEqual(set(entries), {"audit.json", "final-source-manifest.json"})
            for name, expected in entries.items():
                self.assertEqual(expected, hashlib.sha256((output / name).read_bytes()).hexdigest())


if __name__ == "__main__":
    unittest.main()
