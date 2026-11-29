"""Synthetic report classification only; no Go execution or live services."""
import json
from pathlib import Path
import tempfile
import unittest

import runtime_task_boundary_report as report


class ReportTests(unittest.TestCase):
    def fixture(self, folder):
        task = [{'Action': 'pass', 'Package': report.TASK_PACKAGE, 'Test': name}
                for name in report.EXPECTED_TESTS]
        task.append({'Action': 'pass', 'Package': report.TASK_PACKAGE})
        adapter = [{'Action': 'pass', 'Package': report.CONTAINER_PACKAGE}]
        self.write(folder/'taskruntime-race.jsonl', task)
        self.write(folder/'container-compile.jsonl', adapter)
        (folder/'taskruntime-exit.txt').write_text('0')
        (folder/'container-exit.txt').write_text('0')
        return {'source': 'success', 'task': 'success', 'adapter': 'success'}

    def write(self, path, rows):
        path.write_text(''.join(json.dumps(row)+'\n' for row in rows), encoding='utf8')

    def test_all_eight_and_compile_only_success_still_do_not_claim_full_roles(self):
        with tempfile.TemporaryDirectory(dir=Path(__file__).parent, prefix='_report-test-') as tmp:
            folder = Path(tmp).resolve()
            self.assertEqual(folder.parent, Path(__file__).resolve().parent)
            result = report.summarize(folder, self.fixture(folder))
            self.assertTrue(result['passed'])
            self.assertEqual(result['taskruntime_race']['top_level_pass'], 8)
            self.assertEqual(result['default_container_compile_link']['test_functions_executed'], 0)
            self.assertFalse(result['full_process_role_separation_verified'])

    def test_zero_tests_cannot_be_a_race_pass(self):
        with tempfile.TemporaryDirectory(dir=Path(__file__).parent, prefix='_report-test-') as tmp:
            folder = Path(tmp).resolve()
            self.assertEqual(folder.parent, Path(__file__).resolve().parent)
            outcomes = self.fixture(folder)
            self.write(folder/'taskruntime-race.jsonl', [{'Action': 'pass', 'Package': report.TASK_PACKAGE}])
            self.assertFalse(report.summarize(folder, outcomes)['passed'])

    def test_failed_skipped_or_unrun_cannot_be_rewritten_as_success(self):
        with tempfile.TemporaryDirectory(dir=Path(__file__).parent, prefix='_report-test-') as tmp:
            folder = Path(tmp).resolve()
            self.assertEqual(folder.parent, Path(__file__).resolve().parent)
            outcomes = self.fixture(folder)
            for action in ('fail', 'skip'):
                self.fixture(folder)
                with (folder/'taskruntime-race.jsonl').open('a', encoding='utf8') as f:
                    f.write(json.dumps({'Action': action, 'Package': report.TASK_PACKAGE})+'\n')
                self.assertFalse(report.summarize(folder, outcomes)['passed'])
            self.fixture(folder)
            self.assertFalse(report.summarize(folder, dict(outcomes, adapter='skipped'))['passed'])
            (folder/'container-exit.txt').write_text('1')
            self.assertFalse(report.summarize(folder, outcomes)['passed'])

    def test_container_test_execution_refuses_compile_only_claim(self):
        with tempfile.TemporaryDirectory(dir=Path(__file__).parent, prefix='_report-test-') as tmp:
            folder = Path(tmp).resolve()
            self.assertEqual(folder.parent, Path(__file__).resolve().parent)
            outcomes = self.fixture(folder)
            self.write(folder/'container-compile.jsonl', [
                {'Action': 'run', 'Package': report.CONTAINER_PACKAGE, 'Test': 'Unexpected'},
                {'Action': 'pass', 'Package': report.CONTAINER_PACKAGE}])
            result = report.summarize(folder, outcomes)
            self.assertFalse(result['passed'])
            self.assertEqual(result['default_container_compile_link']['test_functions_executed'], 1)


if __name__ == '__main__':
    unittest.main(verbosity=2)
