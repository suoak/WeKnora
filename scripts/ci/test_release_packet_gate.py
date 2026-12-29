"""Exercise the operator gate without touching a release entry or live resources."""
import os
import runpy
import sys
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

gate = runpy.run_path(str(Path(__file__).with_name("release_packet_gate.py")))
SHA = "b" * 40


class Gate(unittest.TestCase):
    def invoke(self, *flags, failed=False, ci=False, status=None):
        args = ["gate", str(Path(__file__).resolve()), "a" * 64, SHA, "app", *flags]
        check = Mock(side_effect=ValueError("invalid") if failed else None, return_value={})
        once = Mock(return_value=status or {
            "source_sha": SHA, "status": "REPLACED_TEST_ANON_401", "migration": False,
        })
        with patch.dict(os.environ, {"CI": "true" if ci else "", "GITHUB_ACTIONS": ""}), \
                patch.object(sys, "argv", args), \
                patch.object(runpy, "run_path", return_value={"execute_once": once}) as load, \
                patch.dict(gate["main"].__globals__, {"check": check}):
            self.once = once
            self.load = load
            gate["main"]()

    def test_default_never_loads(self):
        self.invoke()
        self.load.assert_not_called()

    def test_invalid_never_loads(self):
        for options in ({"failed": True}, {"ci": True}):
            with self.assertRaises(ValueError):
                self.invoke("--execute-once", **options)
            self.load.assert_not_called()

    def test_one_invocation(self):
        self.invoke("--execute-once")
        self.once.assert_called_once_with()

    def test_inconsistent_receipt_no_retry(self):
        for status in ({"status": "UNKNOWN"}, {"source_sha": "c" * 40,
                       "status": "REPLACED_TEST_ANON_401", "migration": False}):
            with self.assertRaises(ValueError):
                self.invoke("--execute-once", status=status)
            self.once.assert_called_once_with()


if __name__ == "__main__":
    unittest.main(verbosity=2)
