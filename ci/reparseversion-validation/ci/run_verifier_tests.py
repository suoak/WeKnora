"""Save raw local boundary-test output, including named subtest decisions."""
import json
from pathlib import Path
import sys
import unittest

import test_verify_ci


class Result(unittest.TextTestResult):
    def addSubTest(self, test, subtest, err):
        super().addSubTest(test, subtest, err)
        self.stream.writeln("subtest " + str(subtest) + (" PASS" if err is None else " FAIL"))


if __name__ == "__main__":
    log = Path(sys.argv[1])
    suite = unittest.defaultTestLoader.loadTestsFromModule(test_verify_ci)
    with log.open("w", encoding="utf-8") as stream:
        result = unittest.TextTestRunner(stream=stream, verbosity=2, resultclass=Result).run(suite)
    summary = {"tests": result.testsRun, "failures": len(result.failures), "errors": len(result.errors),
               "skipped": len(result.skipped), "success": result.wasSuccessful()}
    log.with_suffix(".summary.json").write_text(json.dumps(summary, sort_keys=True) + "\n", encoding="utf-8")
    print(json.dumps(summary, sort_keys=True))
    sys.exit(0 if result.wasSuccessful() else 1)
