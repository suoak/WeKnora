"""Offline single-backup admission. All files and identities are synthetic."""
from contextlib import ExitStack
import json
from pathlib import Path
import unittest
from unittest.mock import patch

import test_knowhub_retention_components as fixtures

ce = fixtures.evidence
runtime = fixtures.retention


class SingleTests(unittest.TestCase):
    def setUp(self):
        f = fixtures.ComponentTests()
        self.f = f
        self.addCleanup(f.doCleanups)
        f.setUp()
        self.stack = ExitStack()
        self.addCleanup(self.stack.close)
        self.stack.enter_context(patch.object(ce.socket, 'gethostname', return_value='test'))
        self.config = dict(f.config, retention_policy=ce.SINGLE, rollback_groups=1,
                           staging_grace_hours=48, max_delete_files=4, max_delete_archive_bytes=10240,
                           max_delete_images=5, managed_directory_hints=['release'],
                           max_depth=5, max_scan_directories=100)
        self.events = f.timeline
        self.refs = f.bundle['releases']
        self.report = f.store(b'Synthetic approval scope for isolated regression.', '.report')
        self.bundle = dict(format=ce.SINGLE, host='test', schema=3074, db_identity_sha256='a'*64,
                           reviewed_utc='2020-01-05T00:00:00Z', reviewer='synthetic', report_sha256=self.report,
                           protection_sha256=ce.protection_hash(self.config), delta={}, archive_files={},
                           retire_images=['sha256:' + '1'*64])
        self.proof = dict.fromkeys(('auth', 'health', 'direct_app_restored', 'direct_app_scope_unchanged', 'route_released',
                                    'opening_authorized', 'protected_unchanged', 'queue_verified',
                                    'old_app_stopped'), True)
        self.proof.update(db_identity_sha256='a'*64, schema=3074, schema_dirty=False,
                          verified_utc='2020-01-03T01:00:00Z', frontend_revision='f'*40)
        self.refresh()
        self.path = f.root / 'config.json'
        self.state = f.root / 'state'
        self.containers = [dict(c, Name=n, Mounts=[], Config={}) for n, c in f.live.items()]
        for n, group in zip(('docreader', 'mcp'), f.groups):
            self.containers.append(dict(Name='/WeKnora-'+n, Image=group['images']['app'],
                                        Id=n, Config={}, State={'Running': True}, Mounts=[]))
        for image in f.images.values():
            image.update(Created='2020-01-01T00:00:00Z', RepoTags=[])
        for name, value in dict(healthy=None, docker_images=f.images, docker_containers=self.containers,
                                process_usage=(set(), []), storage=[], run=b'',
                                receipt_paths=sorted(Path(r['path']) for r in f.originals)).items():
            self.stack.enter_context(patch.object(runtime, name, return_value=value))
        self.stack.enter_context(patch.object(runtime, 'unlink_archive', side_effect=AssertionError))
        self.stack.enter_context(patch.object(runtime, 'retire_image', side_effect=AssertionError))

    def document(self, ref):
        return json.loads((self.f.documents / (ref+'.json')).read_bytes())

    def refresh(self):
        self.bundle['releases'] = self.refs[:2]
        for p, ref in self.events[0].items():
            self.proof[p] = self.document(ref)[p]
            self.proof[p+'_receipt_sha256'] = ref

    def pin(self):
        inventory = {r['path']: ce.sha256(Path(r['path']).read_bytes()) for r in self.f.originals}
        self.bundle.update(current_sha256=self.f.store(self.proof),
                           ledger_sha256=self.f.store(dict(host='test', events=self.events, inventory=inventory)))
        self.config['component_release_sha256'] = self.f.store(self.bundle)
        return json.dumps(self.config).encode()

    def preview(self):
        self.f.write(self.path, self.pin())
        return runtime.execute(self.path, self.state, False)

    def replace_app(self, schema, **overrides):
        old = self.events[0]['app']
        data = dict(self.document(old), schema=schema)
        data.update(overrides)
        ref = self.f.store(data)
        self.events[0]['app'] = ref
        row = self.f.originals[0]
        row['data'] = data
        self.f.write(Path(row['path']), (self.f.documents / (ref+'.json')).read_bytes())
        final = self.document(self.refs[0])
        part = final['components']['app']
        proof = self.document(part['verification_sha256'])
        proof['receipt'] = ref
        part.update(receipt=ref, verification_sha256=self.f.store(proof))
        self.refs[0] = self.f.store(final)
        self.bundle['schema'] = self.proof['schema'] = schema
        self.refresh()

    def test_schema_3077_reuses_3074_frontend_and_preserves_only_prior_backup(self):
        self.replace_app(3077)
        with patch.object(runtime, 'run', side_effect=self.inspect):
            report = self.preview()
        self.assertEqual(len(report['selected_groups']), 1)
        backup, = report['historical_backups']
        self.assertEqual(backup['deployment_schema'], 3074)
        self.assertEqual(backup['images']['frontend'], self.proof['frontend']['image'])
        self.assertEqual(backup['images']['app'], 'sha256:'+'2'*64)
        self.assertFalse(report['same_database_rollback_authorized'])
        self.assertEqual([x['id'] for x in report['image_plan']], self.bundle['retire_images'])
        self.assertEqual(report['images_removed'], [])

    def inspect(self, *args):
        if args[:3] == ('docker', 'image', 'inspect'):
            return json.dumps([self.f.images[args[3]]]).encode()
        return b''

    def test_stopped_container_still_protects_old_image(self):
        self.containers.append(dict(Id='exit', Name='/exited', Config={}, Mounts=[],
                                    Image=self.bundle['retire_images'][0], State={'Running': False}))
        with patch.object(runtime, 'run', side_effect=self.inspect):
            self.assertEqual(self.preview()['image_plan'], [])

    def test_missing_or_wrong_current_proof(self):
        for key, val in [('frontend_revision','b'*40), ('schema_dirty',True), ('schema',3077),
                         ('verified_utc','2020-01-01T01:00:00Z'), ('queue_verified',False),
                         ('app_receipt_sha256','0'*64), ('db_identity_sha256','0'*64),
                         ('synthetic',True), ('auth',False)]:
            with self.subTest(key=key), patch.dict(self.proof, {key:val}), self.assertRaises(ValueError):
                self.preview()

    def test_final_current_ingress_contract(self):
        self.pin()
        ce.single_current_proof(self.proof)
        for old_value in (True, False):
            with self.subTest(old_value=old_value), self.assertRaisesRegex(ValueError, 'current proof fields'):
                ce.single_current_proof(dict(self.proof, direct_app_closed=old_value))
        legacy = dict(self.proof)
        del legacy['direct_app_restored']
        del legacy['direct_app_scope_unchanged']
        legacy['direct_app_closed'] = True
        with self.assertRaisesRegex(ValueError, 'current proof fields'):
            ce.single_current_proof(legacy)
        for key in ('direct_app_restored', 'direct_app_scope_unchanged'):
            missing = dict(self.proof)
            del missing[key]
            with self.subTest(key=key, missing=True), self.assertRaisesRegex(ValueError, 'current proof fields'):
                ce.single_current_proof(missing)
            for value in (False, None, 1, 'true'):
                with self.subTest(key=key, value=value), self.assertRaisesRegex(ValueError, 'current direct app ingress'):
                    ce.single_current_proof(dict(self.proof, **{key: value}))
        with self.assertRaisesRegex(ValueError, 'current proof fields'):
            ce.single_current_proof(dict(self.proof, synthetic=False))

    def test_final_current_full_publisher_field_shape(self):
        self.pin()
        expected = set(('app app_receipt_sha256 auth db_identity_sha256 direct_app_restored '
                        'direct_app_scope_unchanged frontend frontend_receipt_sha256 frontend_revision '
                        'health old_app_stopped opening_authorized protected_unchanged queue_verified '
                        'route_released schema schema_dirty verified_utc').split())
        self.assertEqual(set(self.proof), expected)
        with patch.object(runtime, 'run', side_effect=self.inspect):
            self.assertEqual(self.preview()['images_removed'], [])

    def test_legacy_closed_field_rejected_by_real_admission(self):
        self.proof['direct_app_closed'] = True
        with patch.object(runtime, 'run', side_effect=self.inspect), self.assertRaisesRegex(ValueError, 'current proof fields'):
            self.preview()

    def test_unverified_current_or_missing_prior(self):
        for refs in (self.refs[1:], self.refs[:1], self.refs[::2]):
            with patch.dict(self.bundle, releases=refs), self.assertRaises(ValueError):
                self.preview()

    def test_dirty_native(self):
        self.replace_app(3077, schema_dirty=True)
        with self.assertRaisesRegex(ValueError, 'replacement receipt'):
            self.preview()

    def test_reject_console(self):
        self.replace_app(3077, receipt_written=True)
        with self.assertRaises(ValueError):
            self.preview()

    def test_unrecognized_schema(self):
        self.replace_app(3078)
        with self.assertRaises(ValueError):
            self.preview()

    def test_wrong_direction(self):
        # Keep the chronological order intact, but make the oldest APP newer-schema.
        ref = self.events[-1]['app']
        replacement = self.f.store(dict(self.document(ref), schema=3077))
        self.events[-1]['app'] = replacement
        self.f.write(Path(self.f.originals[2]['path']), (self.f.documents / (replacement+'.json')).read_bytes())
        with self.assertRaisesRegex(ValueError, 'downgrade'):
            self.preview()

    def test_no_shared_retirement(self):
        self.bundle['retire_images'] = [self.proof['frontend']['image']]
        with self.assertRaisesRegex(ValueError, 'retired image scope'):
            self.preview()

    def test_single_count_cannot_opt_in(self):
        del self.config['retention_policy']
        with self.assertRaises(ValueError):
            self.preview()

    def test_single_transition_requires_reviewed_exact_delta(self):
        old = self.pin()
        self.f.write(self.path, old)
        delta = dict(base_sha256=ce.sha256(old), component_pin=self.config['component_release_sha256'],
                     derived_pin=None, removed_dirs=[], removed_images=[], extra_protected_paths=[],
                     extra_protected_images=[])
        self.bundle['delta'] = delta
        def update():
            ce.update_config(self.path, ce.sha256(old), self.pin(), self.state, runtime.validate_update)
        with patch.dict(delta, removed_images=['other']), self.assertRaisesRegex(ValueError, 'delta'):
            update()
        self.assertEqual(self.path.read_bytes(), old)
        update()
        self.assertEqual(self.path.read_bytes(), self.pin())

    def test_three_deployments_promote_previous_only_after_new_acceptance(self):
        # Initial policy has B/F and A/F. C/F has appeared on disk and is live.
        with patch.object(self, 'events', self.events[1:]), patch.object(self, 'refs', self.refs[1:]), \
                patch.object(self.f, 'originals', self.f.originals[1:]), patch.dict(self.bundle), \
                patch.dict(self.proof):
            self.proof['verified_utc'] = '2020-01-02T01:00:00Z'
            self.bundle['retire_images'] = []
            self.refresh()
            old = self.pin()
        self.f.write(self.path, old)
        self.bundle['delta'] = dict(base_sha256=ce.sha256(old), component_pin=self.config['component_release_sha256'],
                                    derived_pin=None, removed_dirs=[], removed_images=self.bundle['retire_images'],
                                    extra_protected_paths=[], extra_protected_images=[])
        self.replace_app(3077)
        def update():
            ce.update_config(self.path, ce.sha256(old), self.pin(), self.state, runtime.validate_update)
        with patch.dict(self.proof, auth=False), self.assertRaises(ValueError):
            update()
        self.assertEqual(self.path.read_bytes(), old)
        with self.assertRaises(ValueError):
            runtime.execute(self.path, self.state, False)
        update()
        with patch.object(runtime, 'run', side_effect=self.inspect):
            result = runtime.execute(self.path, self.state, False)
        self.assertEqual(result['historical_backups'][0]['images']['app'], 'sha256:'+'2'*64)
        self.assertEqual(result['image_plan'][0]['id'], 'sha256:'+'1'*64)

    def test_single_cas_rechecks_inventory_after_fsync(self):
        old = self.pin()
        self.f.write(self.path, old)
        self.bundle['delta'] = dict(base_sha256=ce.sha256(old), component_pin=self.config['component_release_sha256'],
                                    derived_pin=None, removed_dirs=[], removed_images=[],
                                    extra_protected_paths=[], extra_protected_images=[])
        proposal = self.pin()
        def drift(fd):
            self.containers[0]['Mounts'] = [{'Source': str(self.f.release)}]
        with patch.object(ce.os, 'fsync', side_effect=drift), self.assertRaises(ValueError):
            ce.update_config(self.path, ce.sha256(old), proposal, self.state, runtime.validate_update)
        self.assertEqual(self.path.read_bytes(), old)

    def test_derived_pin_and_independent_protections(self):
        old = dict(self.config, rollback_groups=2, derived_pair_bundle={'sha256':'e'*64})
        old.pop('retention_policy')
        old.pop('component_release_sha256')
        old['extra_protected_paths'] = [str(self.f.root / 'independent')]
        before = (self.f.groups, [], [], dict(app_receipt_sha256=self.events[-1]['app'],
                                             frontend_receipt_sha256=self.events[-1]['frontend']), None)
        current = [dict(component_sources={}, metadata=str(self.f.documents / 'pin'),
                        images={p:self.proof[p]['image'] for p in ce.PARTS})]
        removed = sorted({i for g in self.f.groups for i in g['images'].values()} -
                         set(current[0]['images'].values()))
        delta = dict(base_sha256='0'*64, component_pin=None, derived_pin='e'*64,
                     removed_dirs=[str(self.f.release)], removed_images=removed,
                     extra_protected_paths=old['extra_protected_paths'], extra_protected_images=[])
        proposed = (current, [], [], {}, dict(delta=delta, journal={'events':self.events}))
        with self.assertRaisesRegex(ValueError, 'independent protection'):
            runtime.reviewed_delta(old, self.config, before, proposed, self.containers)
        self.config['extra_protected_paths'] = old['extra_protected_paths']
        delta['extra_protected_paths'] = []
        runtime.reviewed_delta(old, self.config, before, proposed, self.containers)
        with patch.dict(delta, derived_pin=None), self.assertRaisesRegex(ValueError, 'delta'):
            runtime.reviewed_delta(old, self.config, before, proposed, self.containers)

    def test_known_inventory_digest_change(self):
        self.f.write(self.path, self.pin())
        raw_path = Path(self.f.originals[-1]['path'])
        self.f.write(raw_path, raw_path.read_bytes()+b' ')
        with self.assertRaisesRegex(ValueError, 'inventory'):
            runtime.execute(self.path, self.state, False)

    def test_fake_origin(self):
        self.replace_app(3077, synthetic=True)
        with self.assertRaisesRegex(ValueError, 'native event'):
            self.preview()

    def test_migration_does_not_require_a_second_legacy_rollback(self):
        groups = self.f.groups[:2]
        records = [dict(path=g['metadata'], data=dict(passed=True, **g)) for g in groups]
        with self.assertRaisesRegex(ValueError, 'fewer than two'):
            runtime.choose_groups(records, self.f.images, groups[0]['images'], 2)
        selected, _ = runtime.choose_groups(records, self.f.images, groups[0]['images'], 2, migrating=True)
        self.assertEqual(selected, groups)

    def test_reject_unknown_scanned_legacy_even_if_listed(self):
        path = self.f.release / 'deploy-status.json'
        self.f.write(path, b'{"passed":true}')
        self.f.originals.append(dict(path=str(path), data={'passed': True}))
        with patch.object(runtime, 'receipt_paths', return_value=sorted(Path(r['path']) for r in self.f.originals)):
            with self.assertRaisesRegex(ValueError, 'unrecognized legacy record'):
                self.preview()
