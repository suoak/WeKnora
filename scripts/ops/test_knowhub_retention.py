import importlib.util
from pathlib import Path
import tempfile
import time
import unittest
import json
import os
import subprocess
from contextlib import ExitStack
from unittest.mock import patch

spec = importlib.util.spec_from_file_location('retention', Path(__file__).with_name('knowhub_retention.py'))
retention = importlib.util.module_from_spec(spec)
spec.loader.exec_module(retention)


class RetentionTests(unittest.TestCase):
    def fixture(self):
        images, records, pairs = {}, [], []
        for n in range(5):
            sha = str(n) * 40
            pair = {c: 'sha256:' + str(n) * 63 + suffix for c, suffix in [('app', 'a'), ('frontend', 'f')]}
            images.update({i: {'Config': {'Labels': {retention.REVISION: sha}}} for i in pair.values()})
            records.append({'path': '/releases/' + sha + '/deploy-status.json', 'data': {'passed': True, 'source_sha': sha, 'finished': n + 1, 'runtime': {c: {'image': i} for c, i in pair.items()}}})
            pairs.append(pair)
        return images, records, pairs

    def test_two_complete_pairs_by_deployment_time(self):
        images, records, pairs = self.fixture()
        selected, _ = retention.choose_groups(records, images, pairs[-1], 2)
        self.assertEqual([g['images'] for g in selected], pairs[-1:1:-1])

    def test_failed_new_build_does_not_evict_rollback(self):
        images, records, pairs = self.fixture()
        records[-1]['data']['passed'] = False
        selected, _ = retention.choose_groups(records, images, pairs[-2], 2)
        self.assertEqual([g['images'] for g in selected], [pairs[3], pairs[2], pairs[1]])

    def test_auto_rollback_receipt_not_successful_pair(self):
        images, records, pairs = self.fixture()
        records[-1]['data']['automatic_rollback'] = True
        selected, _ = retention.choose_groups(records, images, pairs[-2], 2)
        self.assertNotIn(pairs[-1], [g['images'] for g in selected])

    def test_missing_current_receipt_fails_closed(self):
        images, records, pairs = self.fixture()
        with self.assertRaises(ValueError):
            retention.choose_groups(records[:-1], images, pairs[-1], 2)

    def test_top_level_image_receipts_select_latest_two_rollbacks(self):
        images, records, pairs = self.fixture()
        for record in records[-3:]:
            record['data']['images'] = {c: row['image'] for c, row in record['data'].pop('runtime').items()}
        selected, _ = retention.choose_groups(records, images, pairs[-1], 2)
        self.assertEqual([g['images'] for g in selected], [pairs[4], pairs[3], pairs[2]])

    def test_conflicting_receipt_forms_fail_closed(self):
        images, records, pairs = self.fixture()
        records[-1]['data']['images'] = pairs[-2]
        with self.assertRaisesRegex(ValueError, 'current healthy pair'):
            retention.choose_groups(records, images, pairs[-1], 2)

    def test_top_level_images_require_success_complete_pair_and_revision(self):
        for defect in ['failed', 'rollback', 'incomplete', 'revision']:
            with self.subTest(defect=defect):
                images, records, pairs = self.fixture()
                current = records[-1]['data']
                current['images'] = {c: row['image'] for c, row in current.pop('runtime').items()}
                if defect == 'failed':current['passed'] = False
                if defect == 'rollback':current['automatic_rollback'] = True
                if defect == 'incomplete':current['images'].pop('frontend')
                if defect == 'revision':images[pairs[-1]['app']]['Config']['Labels'][retention.REVISION] = 'a' * 40
                with self.assertRaisesRegex(ValueError, 'current healthy pair'):
                    retention.choose_groups(records, images, pairs[-1], 2)

    def test_extra_receipt_directories_do_not_expand_archive_scan(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            extra = root / 'knowhub-historical-evidence-20261213' / 'candidate'
            extra.mkdir(parents=True)
            receipt = extra / 'deploy-status.json'
            receipt.write_text('{}')
            (extra / 'old.dump').write_bytes(b'PGDMP')
            config = {'scan_roots': [str(root)], 'managed_directory_hints': ['release'], 'receipt_directory_hints': ['evidence'], 'max_depth': 6, 'max_scan_directories': 100}
            self.assertEqual(list(retention.walk_managed(config, [])), [])
            self.assertEqual(list(retention.walk_managed(config, [], True)), [receipt])
            self.assertEqual(list(retention.walk_managed(config, [extra], True)), [])

    def test_partial_pair_cannot_be_rollback(self):
        images, records, pairs = self.fixture()
        del images[pairs[3]['frontend']]
        selected, _ = retention.choose_groups(records, images, pairs[-1], 2)
        self.assertEqual([g['images'] for g in selected[1:]], [pairs[2], pairs[1]])

    def test_changed_revision_cannot_qualify(self):
        images, records, pairs = self.fixture()
        images[pairs[3]['app']]['Config']['Labels'][retention.REVISION] = 'a' * 40
        selected, _ = retention.choose_groups(records, images, pairs[-1], 2)
        self.assertNotIn(pairs[3], [g['images'] for g in selected])

    def test_unknown_component_builds_not_retired(self):
        selected, retired, state = retention.component_retention({'mcp': 'new'}, {'mcp': ['old1', 'old2', 'old3']}, {i: {} for i in ['new', 'old1', 'old2', 'old3', 'unknown']}, 2)
        self.assertEqual(selected['mcp'], ['new', 'old1', 'old2'])
        self.assertEqual(retired, {'old3'})
        self.assertNotIn('unknown', state['mcp'])

    def check_archive(self, content=b'PGDMP' + b'x' * 100, **overrides):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        path = Path(temporary.name).resolve() / 'old.dump'
        path.write_bytes(content)
        now = time.time()
        # Future evaluation time exercises real file stat/signature without changing ctime.
        args = {'path': path, 'config': {'backup_days': 30, 'staging_grace_hours': 48}, 'now': now + 40 * retention.DAY, 'protected_dirs': [], 'protected_shas': [], 'mounts': [], 'open_inodes': set(), 'arguments': [], 'references': []}
        args.update(overrides)
        return path, args

    def test_old_backup_admitted_but_recent_30days_retained(self):
        path, args = self.check_archive()
        self.assertEqual(retention.archive_candidate(**args)['path'], str(path))
        args['now'] = time.time() + 29 * retention.DAY
        self.assertIsNone(retention.archive_candidate(**args))

    def test_old_current_or_rollback_archive_retained(self):
        path, args = self.check_archive()
        args['protected_dirs'] = [path.parent]
        self.assertIsNone(retention.archive_candidate(**args))

    def test_mounted_or_open_backup_retained(self):
        path, args = self.check_archive()
        args['mounts'] = [path.parent]
        self.assertIsNone(retention.archive_candidate(**args))
        args['mounts'] = []
        st = path.stat()
        args['open_inodes'] = {(st.st_dev, st.st_ino)}
        self.assertIsNone(retention.archive_candidate(**args))

    def test_process_or_config_referenced_backup_retained(self):
        path, args = self.check_archive()
        args['arguments'] = [str(path).encode()]
        self.assertIsNone(retention.archive_candidate(**args))
        args['arguments'] = []
        args['references'] = ['restore_input=' + str(path)]
        self.assertIsNone(retention.archive_candidate(**args))

    def test_wrong_signature_not_deleted(self):
        _, args = self.check_archive(content=b'ordinary business content')
        self.assertIsNone(retention.archive_candidate(**args))

    def test_symlink_outside_scan_tree_retained(self):
        path, args = self.check_archive()
        link = path.with_name('link.dump')
        try:
            link.symlink_to(path)
        except OSError:
            self.skipTest('symlinks unavailable')
        args['path'] = link
        self.assertIsNone(retention.archive_candidate(**args))

    def execution_fixture(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name).resolve()
        if os.name == 'posix' and os.geteuid() != 0:
            owner = patch.object(retention.component_evidence, 'root_owned', lambda st: st.st_uid == os.geteuid())
            owner.start()
            self.addCleanup(owner.stop)
        images, records, pairs = self.fixture()
        self.images = images
        for im in images.values():
            im.update(Created='2020-01-01T00:00:00Z', RepoTags=[])
        for ident in ['reader', 'mcp']:
            images[ident] = {'Config': {'Labels': {}}, 'Created': '2020-01-01T00:00:00Z', 'RepoTags': []}
        containers = [{'Id': c, 'Name': '/WeKnora-' + c, 'Image': i, 'Config': {'Labels': {}}, 'State': {'Running': True}, 'Mounts': []} for c, i in {**pairs[-1], 'docreader': 'reader', 'mcp': 'mcp'}.items()]
        files = self.files = []
        for n, record in enumerate(records):
            folder = root / ('release-' + str(n))
            folder.mkdir()
            path = folder / 'deploy-status.json'
            path.write_text(json.dumps(record['data']))
            files.append(path)
        old = root / 'obsolete.dump'
        recent = root / 'recent.dump'
        rollback = root / 'release-3' / 'rollback.dump'
        for path in [old, recent, rollback]:
            path.write_bytes(b'PGDMP' + b'x' * 100)
            path.chmod(0o600)
            files.append(path)
        now = time.time() + 40 * retention.DAY
        os.utime(recent, (now, now))
        calls = []
        def run(*args, **kwargs):
            if args[:4] == ('docker', 'volume', 'ls', '-q'):
                return b'volume\n'
            if args[:3] == ('docker', 'image', 'rm'):
                calls.append(args)
                self.assertEqual(args[3], '--no-prune')
                self.assertRegex(args[4], '^sha256:[0-9a-f]{64}$')
                images.pop(args[4])
                return b''
            if args[:3] == ('docker', 'image', 'ls'):
                return ' '.join(i for i in images if i.startswith('sha256:')).encode()
            self.assertEqual(args[:3], ('docker', 'image', 'inspect'))
            return json.dumps([{'Id': args[3], **images[args[3]]}]).encode()
        config = {'rollback_groups': 2, 'initial_component_history': {}, 'extra_protected_images': [], 'backup_days': 30, 'staging_grace_hours': 48, 'max_delete_files': 100, 'max_delete_archive_bytes': 1024**3, 'max_delete_images': 20}
        stack = ExitStack()
        self.addCleanup(stack.close)
        for name, value in [('docker_containers', lambda: containers), ('docker_images', lambda: images), ('healthy', lambda *a: None), ('walk_managed', lambda *a: iter(files)), ('process_usage', lambda: (set(), [])), ('storage', lambda *a: []), ('run', run)]:
            stack.enter_context(patch.object(retention, name, value))
        stack.enter_context(patch.object(retention.subprocess, 'run', side_effect=AssertionError('real Docker')))
        stack.enter_context(patch.object(retention.time, 'time', lambda: now))
        path = root / 'retention.json'
        path.write_text(json.dumps(config))
        path.chmod(0o600)
        return root, path, old, recent, rollback, calls, containers

    def test_apply_unlinks_old_backup_and_only_retires_superseded_pairs(self):
        root, config, old, recent, rollback, calls, _ = self.execution_fixture()
        if os.name != 'posix':
            with self.assertRaisesRegex(ValueError, 'stable archive identity unavailable'):
                retention.execute(config, root / 'state', apply=True)
            self.assertTrue(old.exists())
            old.rename(root / 'held')
            old.write_bytes(b'not an archive')
        report = retention.execute(config, root / 'state', apply=True)
        if os.name == 'posix':
            self.assertFalse(old.exists())
        self.assertTrue(recent.exists() and rollback.exists())
        self.assertEqual(len(report['images_removed']), 4)
        self.assertEqual(len(report['archives_deleted']), int(os.name == 'posix'))
        self.assertTrue(report['passed'])
        self.assertTrue(calls)

    def test_bad_native_ignored_only_by_legacy_cleanup(self):
        root, config, _, _, _, calls, _ = self.execution_fixture()
        bad = root / 'bad-replacement-result.json'
        bad.write_bytes(b'{')
        self.files.append(bad)
        report = retention.execute(config, root / 'state')
        self.assertTrue(report['passed'])
        policy = json.loads(config.read_bytes())
        policy['component_release_sha256'] = 'a'*64
        config.write_bytes(json.dumps(policy).encode())
        with self.assertRaises(json.JSONDecodeError):
            retention.execute(config, root / 'state')
        self.assertEqual(calls, [])

    def test_native_receipt_scan_modes_and_mounts(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            folder = root / 'knowhub-release'
            folder.mkdir()
            normal, native = folder / 'deploy-status.json', folder / 'fe-replacement-result.json'
            normal.write_bytes(b'{}')
            native.write_bytes(b'{')
            config = dict(scan_roots=[str(root)], managed_directory_hints=['release'],
                          max_depth=2, max_scan_directories=20)
            self.assertEqual(retention.receipt_paths(config, [], mode='legacy'), [normal])
            for mode in ('bootstrap', 'component'):
                self.assertEqual(retention.receipt_paths(config, [], mode=mode), [normal, native])
                self.assertEqual(retention.receipt_paths(config, [folder], mode=mode), [])

    def test_mount_changed_after_planning(self):
        root, config, old, _, _, calls, containers = self.execution_fixture()
        save = retention.atomic_json
        def remount(path, report):
            save(path, report)
            if report.get('deleting_archive'):
                containers[0]['Mounts'] = [{'Source':str(root)}]
        with patch.object(retention, 'atomic_json', remount), self.assertRaisesRegex(ValueError, 'state changed'):
            retention.execute(config, root / 'state', apply=True)
        self.assertTrue(old.exists())
        self.assertEqual(calls, [])

    def test_archive_replaced_at_intent(self):
        root, config, old, _, _, calls, _ = self.execution_fixture()
        save = retention.atomic_json
        def replace(path, report):
            save(path, report)
            if report.get('deleting_archive') and not (root / 'held').exists():
                old.rename(root / 'held')
                old.write_bytes(b'PGDMPnew')
        with patch.object(retention, 'atomic_json', replace), self.assertRaisesRegex(ValueError, 'archive changed'):
            retention.execute(config, root / 'state', apply=True)
        self.assertEqual(old.read_bytes(), b'PGDMPnew')
        self.assertEqual(calls, [])

    def test_image_retagged_at_intent(self):
        root, config, old, _, _, calls, _ = self.execution_fixture()
        old.write_bytes(b'held')
        save = retention.atomic_json
        def retag(path, report):
            save(path, report)
            if report.get('removing_image'):
                self.images[report['removing_image']]['RepoTags'] = ['synthetic:live']
        with patch.object(retention, 'atomic_json', retag), self.assertRaisesRegex(ValueError, 'tags changed'):
            retention.execute(config, root / 'state', apply=True)
        self.assertEqual(calls, [])

    def test_tagged_images_held(self):
        root, config, old, _, _, calls, _ = self.execution_fixture()
        old.write_bytes(b'held')
        for im in self.images.values():
            im['RepoTags'] = ['synthetic:hold']
        report = retention.execute(config, root / 'state', apply=True)
        self.assertEqual(report['image_plan'], [])
        self.assertEqual(calls, [])

    def test_docker_inventory_failure_is_not_absence(self):
        ident = 'sha256:'+'a'*64
        with patch.object(retention, 'run', side_effect=[
                json.dumps([{'Id':ident,'RepoTags':[]}]), b'', RuntimeError('inventory failed')]):
            with self.assertRaisesRegex(RuntimeError, 'inventory failed'):
                retention.retire_image(ident, set())

    def test_dry_run_keeps_real_files_and_performs_no_docker_mutation(self):
        root, config, old, recent, rollback, calls, _ = self.execution_fixture()
        report = retention.execute(config, root / 'state')
        self.assertTrue(old.exists() and recent.exists() and rollback.exists())
        self.assertEqual(calls, [])
        self.assertEqual(report['archives_deleted'], [])

    def test_deployment_change_stops_before_unlink(self):
        root, config, old, _, _, _, containers = self.execution_fixture()
        with patch.object(retention, 'docker_containers', side_effect=[containers, []]):
            with self.assertRaisesRegex(ValueError, 'state changed'):
                retention.execute(config, root / 'state', apply=True)
        self.assertTrue(old.exists())


if __name__ == '__main__':
    unittest.main()
