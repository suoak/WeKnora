import importlib.util
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location('guard', Path(__file__).with_name('dispatch_guard.py'))
guard = importlib.util.module_from_spec(spec)
spec.loader.exec_module(guard)


class DispatchGuardTests(unittest.TestCase):
    def setUp(self):
        self.env = {
            'GITHUB_ACTIONS': 'true', 'RUNNER_ENVIRONMENT': 'github-hosted',
            'GITHUB_EVENT_NAME': 'workflow_dispatch',
            'GITHUB_REPOSITORY_ID': '1341379570', 'GITHUB_REPOSITORY': 'suoak/WeKnora',
            'WIKI_DIAG_CONTROL_SHA': 'a'*40, 'GITHUB_WORKFLOW_SHA': 'a'*40,
            'GITHUB_SHA': 'a'*40, 'WIKI_DIAG_TARGET_SHA': guard.SOURCE,
            'GITHUB_WORKFLOW_REF': 'suoak/WeKnora/.github/workflows/wiki-source-diagnostics.yml@refs/heads/reviewed',
        }

    def test_exact_approved_identity(self):
        self.assertEqual(guard.validate(self.env), 'a'*40)

    def test_repository_id_and_name_each_rejected(self):
        for key, value in [('GITHUB_REPOSITORY_ID', '1'), ('GITHUB_REPOSITORY', 'fork/WeKnora')]:
            with self.subTest(key=key):
                env = dict(self.env, **{key: value})
                with self.assertRaisesRegex(ValueError, '^repository_not_allowed$'):
                    guard.validate(env)

    def test_control_pin_is_full_exact_and_platform_bound(self):
        for value in ['', 'main', 'a'*39, 'A'*40, 'b'*40, 'a'*40+'\n', '$(touch secret)']:
            with self.subTest(value=value):
                with self.assertRaises(ValueError):
                    guard.validate(dict(self.env, WIKI_DIAG_CONTROL_SHA=value))
        with self.assertRaisesRegex(ValueError, '^control_pin_mismatch$'):
            guard.validate(dict(self.env, GITHUB_WORKFLOW_SHA='b'*40))
        with self.assertRaisesRegex(ValueError, '^control_pin_mismatch$'):
            guard.validate(dict(self.env, GITHUB_SHA='b'*40))

    def test_arbitrary_target_ref_script_url_and_injection_rejected(self):
        for value in ['main', 'b'*40, guard.SOURCE+'\n', '../run.sh',
                      'https://example.invalid/payload', '$(touch secret)', '']:
            with self.subTest(value=value):
                with self.assertRaisesRegex(ValueError, '^source_pin_not_allowed$'):
                    guard.validate(dict(self.env, WIKI_DIAG_TARGET_SHA=value))

    def test_host_event_and_foreign_workflow_rejected(self):
        for key, value in [('RUNNER_ENVIRONMENT', 'self-hosted'), ('GITHUB_ACTIONS', 'false'),
                           ('GITHUB_EVENT_NAME', 'push'),
                           ('GITHUB_WORKFLOW_REF', 'fork/repo/.github/workflows/wiki-source-diagnostics.yml@main')]:
            with self.subTest(key=key):
                with self.assertRaises(ValueError):
                    guard.validate(dict(self.env, **{key: value}))

    def fixture(self, tmp):
        root = Path(tmp)
        control, target = root/'control', root/'target'
        control.mkdir(); target.mkdir()
        workflow = control/'.github/workflows/wiki-source-diagnostics.yml'
        workflow.parent.mkdir(parents=True); workflow.write_bytes(b'approved workflow\n')
        for name in guard.CONTROL_FILES:
            p = target/'scripts/ci/wiki_source_diagnostics'/name
            p.parent.mkdir(parents=True, exist_ok=True); p.write_bytes(('approved '+name+'\n').encode())
        env = dict(self.env, RUNNER_TEMP=str(root))
        def fake_git(repo, *args):
            if args == ('rev-parse', 'HEAD'):
                return (('a'*40 if repo == control else guard.SOURCE)+'\n').encode()
            if args == ('rev-parse', 'HEAD^{tree}'):
                return ((('b'*40) if repo == control else guard.TREE)+'\n').encode()
            if args[0] == 'status': return b''
            if args[0] == 'show':
                path = args[1].split(':', 1)[1]
                return (repo/path).read_bytes()
            raise AssertionError(args)
        return env, control, target, fake_git

    def test_provenance_complete_program_hashes_and_no_secret_projection(self):
        with tempfile.TemporaryDirectory() as tmp:
            env, control, target, fake_git = self.fixture(tmp)
            env.update(SECRET_CANARY='PRIVATE_PROMPT_KEY', PGPASSWORD='PRIVATE_PASSWORD')
            with patch.object(guard, 'git', side_effect=fake_git):
                guard.prepare(env, control, target)
            data=(Path(tmp)/'wiki-source-diagnostics-merge/provenance.json').read_text()
            obj=json.loads(data)
            self.assertEqual(obj['target_source_sha'], guard.SOURCE)
            self.assertEqual(obj['runner_control_sha'], guard.SOURCE)
            self.assertEqual(len(obj['runner_files_sha256']), 3)
            self.assertNotIn('PRIVATE', data)

    def test_mismatched_target_tree_and_runner_bytes_rejected(self):
        with tempfile.TemporaryDirectory() as tmp:
            env, control, target, original = self.fixture(tmp)
            def wrong_tree(repo, *args):
                if repo == target and args == ('rev-parse', 'HEAD^{tree}'): return b'c'*40
                return original(repo, *args)
            with patch.object(guard, 'git', side_effect=wrong_tree):
                with self.assertRaisesRegex(ValueError, '^target_tree_mismatch$'):
                    guard.prepare(env, control, target)
            def wrong_runner(repo, *args):
                if repo == target and args[0] == 'show': return b'other script\n'
                return original(repo, *args)
            with patch.object(guard, 'git', side_effect=wrong_runner):
                with self.assertRaisesRegex(ValueError, '^runner_control_mismatch$'):
                    guard.prepare(env, control, target)

    def test_success_cannot_be_invented_from_missing_or_wrong_source_results(self):
        with tempfile.TemporaryDirectory() as tmp:
            env, control, target, fake_git = self.fixture(tmp)
            env['WIKI_DIAG_RUNNER_EXIT']='0'
            with patch.object(guard, 'git', side_effect=fake_git):
                guard.prepare(env, control, target)
                with self.assertRaisesRegex(ValueError, '^mandatory_result_missing$'):
                    guard.finish(env, control, target)
                out=Path(tmp)/'wiki-source-diagnostics-merge'
                for name in guard.RESULT_FILES: (out/name).write_bytes(b'nonempty\n')
                with self.assertRaisesRegex(ValueError, '^result_source_mismatch$'):
                    guard.finish(env, control, target)
                (out/'source-sha.txt').write_bytes((guard.SOURCE+'\n').encode())
                (out/'result.txt').write_bytes(b'all-gates-passed\n')
                guard.finish(env, control, target)
                self.assertEqual(json.loads((out/'runner-result.json').read_text())['status'], 'passed')

    def test_dirty_control_or_target_rejected(self):
        with tempfile.TemporaryDirectory() as tmp:
            env, control, target, original = self.fixture(tmp)
            for dirty in [control, target]:
                def dirty_git(repo, *args):
                    if repo == dirty and args[0] == 'status': return b'?? unexpected.py\n'
                    return original(repo, *args)
                with patch.object(guard, 'git', side_effect=dirty_git):
                    with self.assertRaisesRegex(ValueError, '_dirty$'):
                        guard.prepare(env, control, target)

    def test_failed_runner_record_is_never_a_pass(self):
        with tempfile.TemporaryDirectory() as tmp:
            env, control, target, fake_git = self.fixture(tmp)
            env['WIKI_DIAG_RUNNER_EXIT'] = '7'
            with patch.object(guard, 'git', side_effect=fake_git):
                guard.prepare(env, control, target)
                guard.finish(env, control, target)
            data = json.loads((Path(tmp)/'wiki-source-diagnostics-merge/runner-result.json').read_text())
            self.assertEqual(data['status'], 'failed')
            self.assertEqual(data['runner_exit'], 7)


if __name__ == '__main__':
    unittest.main(verbosity=2)
