"""Synthetic files/runtime only. Never contacts Docker, HTTP or a deployed site."""
from contextlib import ExitStack
import io
import importlib.util
import json
import os
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent))
import knowhub_retention_components as evidence

spec = importlib.util.spec_from_file_location('retention_components_test_runtime', Path(__file__).with_name('knowhub_retention.py'))
retention = importlib.util.module_from_spec(spec)
spec.loader.exec_module(retention)


class ComponentTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name).resolve()
        if os.name == 'posix' and os.geteuid() != 0:
            owner = patch.object(evidence, 'root_owned', lambda st: st.st_uid == os.geteuid())
            owner.start()
            self.addCleanup(owner.stop)
        self.documents = self.root / 'evidence'
        self.documents.mkdir(mode=0o700)
        self.release = self.root / 'release'
        self.release.mkdir()
        self.live, self.images = {}, {}
        self.config = dict(component_release_directory=str(self.documents), rollback_groups=2,
                           backup_days=30, scan_roots=[str(self.root)], extra_protected_images=[],
                           extra_protected_paths=[], initial_component_history={})
        self.make_chain()

    def write(self, path, raw):
        path.write_bytes(raw)
        path.chmod(0o600)

    def store(self, obj, suffix='.json'):
        raw = obj if isinstance(obj, bytes) else json.dumps(obj).encode()
        ref = evidence.sha256(raw)
        self.write(self.documents / (ref + suffix), raw)
        return ref

    def make_chain(self):
        finals = []
        report = self.store(b'synthetic test report, not a real approval', '.report')
        self.old_images = []
        for n in (3, 2, 1):
            parts = {}
            for part in evidence.PARTS:
                c = str(n) if part == 'app' else 'f'
                source, image, cid = c * 40, 'sha256:' + c * 64, c * 64
                when = '2020-01-0%dT01:00:00Z' % n if part == 'app' else '2020-01-01T00:00:00Z'
                receipt = dict(source_sha=source, source_tree='b'*40, passed=True, rollback_performed=False,
                               schema=3074, schema_dirty=False, global_pass=False, online_validation='ROOT_PENDING',
                               status=part.upper() + '_REPLACED_ONLINE_VALIDATION_ROOT_PENDING', finished_utc=when)
                receipt[part] = dict(id=cid, image=image)
                if part == 'app':
                    receipt.update(scope='APP_ONLY_REPLACEMENT_NO_ONLINE_PASS', phase='completed',
                                   new_image_verified=True, stage_receipt_verified=True, frontend_revision='f'*40)
                else:
                    receipt.update(scope='FRONTEND_ONLY_NO_BROWSER_PASS', journal_sha256='e'*64)
                receipt_ref = self.store(receipt)
                proof = self.store(dict(host='test', component=part, receipt=receipt_ref, verified_utc=when,
                                        result='accepted', report_sha256=report))
                parts[part] = dict(receipt=receipt_ref, source_sha=source, source_tree='b'*40,
                                   container_id=cid, image=image, verified=True, release_dir=str(self.release),
                                   verification_sha256=proof)
                self.images[image] = dict(Id=image, Config={'Labels':{evidence.REVISION:source}})
                if n == 3:
                    self.live['/WeKnora-' + part] = dict(Id=cid, Image=image, State={'Running':True})
            finals.append(self.store(dict(format='component-acceptance-v1', host='test',
                                         accepted_utc='2020-01-0%dT02:00:00Z' % n, components=parts, pair_verified=True)))
        self.groups = []
        for n, c in enumerate(('f', 'b', 'c')):
            pair = {p:'sha256:' + c*63 + ('a' if p == 'app' else 'f') for p in evidence.PARTS}
            for image in pair.values():
                self.images[image] = dict(Id=image, Config={'Labels':{evidence.REVISION:c*40}})
            self.groups.append(dict(source_sha=c*40, images=pair, finished=1577838600-n, metadata=str(self.release / (c + '.json'))))
        self.originals = []
        for ref in finals:
            part = json.loads((self.documents / (ref + '.json')).read_bytes())['components']['app']
            path = self.release / (ref + '-replacement-result.json')
            self.write(path, (self.documents / (part['receipt'] + '.json')).read_bytes())
            self.originals.append(dict(path=str(path), data=json.loads(path.read_bytes())))
        self.bundle = dict(format='component-chain-v2', host='test', releases=finals, legacy_pin=None,
                           legacy_current=self.groups[0]['images'], legacy_groups=self.groups,
                           legacy_dirs=[str(self.release)], protection_sha256=evidence.protection_hash(self.config), schema=3074)
        self.timeline = [{p: json.loads((self.documents / (ref + '.json')).read_bytes())
                          ['components'][p]['receipt'] for p in evidence.PARTS} for ref in finals]
        inherited = self.release / 'base-fe-replacement-result.json'
        self.write(inherited, (self.documents / (self.timeline[-1]['frontend'] + '.json')).read_bytes())
        self.originals.append(dict(path=str(inherited), data=json.loads(inherited.read_bytes())))
        self.journal = self.documents / 'deployment-history.json'
        self.write(self.journal, json.dumps(dict(host='test', legacy_current=self.groups[0]['images'],
                                                 receipts=self.timeline)).encode())
        self.pin()

    def pin(self):
        self.config['component_release_sha256'] = self.store(self.bundle)

    def admit(self, records=None):
        with patch.object(evidence.socket, 'gethostname', return_value='test'):
            return evidence.component_chain(self.config, self.live, self.images, self.originals + (records or []), evidence.Evidence())

    def change_component(self, change):
        ref = self.bundle['releases'][0]
        final = json.loads((self.documents / (ref + '.json')).read_bytes())
        change(final)
        self.bundle['releases'][0] = self.store(final)
        self.pin()

    def frontend_event(self, *, approved=True, **changes):
        # Deploy the frontend from the same revision as the last APP.
        final = json.loads((self.documents / (self.bundle['releases'][0] + '.json')).read_bytes())
        item = final['components']['frontend']
        receipt = json.loads((self.documents / (item['receipt'] + '.json')).read_bytes())
        source, cid, image = '3'*40, 'd'*64, 'sha256:'+'d'*64
        receipt.update(source_sha=source, frontend=dict(id=cid, image=image),
                       finished_utc='2020-01-04T01:00:00Z')
        receipt.update(changes)
        payload = json.dumps(receipt, ensure_ascii=False, indent=2, sort_keys=True).encode()
        ref = self.store(payload)
        path = self.release / 'fe-replacement-result.json'
        self.write(path, payload)
        self.originals.insert(0, dict(path=str(path), data=receipt))
        proof = json.loads((self.documents / (item['verification_sha256'] + '.json')).read_bytes())
        proof.update(receipt=ref, verified_utc=receipt['finished_utc'],
                     result='accepted' if approved else 'pending')
        item.update(source_sha=source, container_id=cid, image=image, receipt=ref,
                    verification_sha256=self.store(proof))
        final['accepted_utc'] = '2020-01-04T02:00:00Z'
        self.images[image] = dict(Id=image, Config={'Labels':{evidence.REVISION:source}})
        self.live['/WeKnora-frontend'] = dict(Id=cid, Image=image, State={'Running':True})
        self.bundle['releases'].insert(0, self.store(final))
        self.timeline.insert(0, dict(self.timeline[0], frontend=ref))
        self.write(self.journal, json.dumps(dict(host='test', legacy_current=self.groups[0]['images'],
                                                 receipts=self.timeline)).encode())
        self.pin()
        return path

    def protection_inventory(self, parts, extra_paths=(), extra_images=(), *, complete=True,
                             report=None, review_changes=None, attachment=b'Synthetic archive and image inventory'):
        scope = dict(host='test', components=parts, extra_protected_paths=list(extra_paths),
                     extra_protected_images=list(extra_images))
        if report is None:
            proof = self.store(attachment, '.report')
            report = dict(format='component-retention-review-v1', scope=scope, reviewer='fixture reviewer',
                          reviewed_utc='2020-01-06T01:00:00Z', evidence_sha256=[proof])
            report.update(review_changes or {})
            report = json.dumps(report).encode()
        return self.store(dict(format='component-retention-inventory-v1', inventory_complete=complete,
                               report_sha256=self.store(report, '.report'), **scope))

    def historical_hold(self, index=2, *, with_inventory=True, extra_paths=None,
                        extra_images=None, inventory_matches=True, **review):
        self.bundle['format'] = 'component-chain-v3'
        final = json.loads((self.documents / (self.bundle['releases'][index] + '.json')).read_bytes())
        parts = final['components']
        for item in parts.values():
            del item['verified']
            del item['verification_sha256']
        held = dict(format='component-protection-v1', host='test', components=parts)
        if with_inventory:
            held['retention_inventory_sha256'] = self.protection_inventory(
                parts, extra_paths or (), extra_images or (), complete=inventory_matches, **review)
        else:
            held['retention_inventory_sha256'] = '0'*64
        self.bundle['releases'][index] = self.store(held)
        self.pin()
        return held

    def test_history_only_is_protected_but_not_a_rollback(self):
        self.frontend_event()
        extra = self.root / 'outside.dump'
        self.write(extra, b'PGDMP outside release directory')
        self.config['extra_protected_paths'] = [str(extra)]
        self.config['extra_protected_images'] = [self.groups[1]['images']['app']]
        self.bundle['protection_sha256'] = evidence.protection_hash(self.config)
        hold = self.historical_hold(extra_paths=[str(extra)], extra_images=self.config['extra_protected_images'])
        hold_image = hold['components']['app']['image']
        self.bootstrap(preview_holds=(hold_image, extra))

    def test_history_only_reports_reject_empty_and_unsubstantiated_evidence(self):
        self.frontend_event()
        for options, reason in (
            ({'report': b''}, 'empty or invalid evidence report'),
            ({'report': ' \t\r\n\u00a0'.encode()}, 'empty or invalid evidence report'),
            ({'report': b'{}'}, 'empty or invalid evidence report'),
            ({'review_changes': {'evidence_sha256': []}}, 'missing historical protection evidence'),
            ({'review_changes': {'scope': {}}}, 'invalid historical protection review'),
            ({'attachment': b'  \t\n'}, 'empty or invalid evidence report'),
            ({'attachment': b'---'}, 'empty or invalid evidence report'),
        ):
            with self.subTest(options=options):
                ref = self.bundle['releases'][2]
                self.historical_hold(**options)
                with self.assertRaisesRegex(ValueError, reason):
                    self.admit()
                self.bundle['releases'][2] = ref
        self.historical_hold()
        self.assertEqual(len(self.admit()[0]), 4)

    def test_history_only_pair_conflicts_with_legacy_receipt_before_any_plan(self):
        self.frontend_event()
        final = json.loads((self.documents / (self.bundle['releases'][0] + '.json')).read_bytes())
        app = final['components']['app']
        raw = json.loads((self.documents / (app['receipt'] + '.json')).read_bytes())
        image, source, cid = 'sha256:' + '4'*64, '4'*40, '4'*64
        when = '2020-01-05T01:00:00Z'
        raw.update(source_sha=source, app=dict(id=cid, image=image), finished_utc=when,
                   frontend_revision=final['components']['frontend']['source_sha'])
        ref = self.store(raw)
        path = self.release / 'next-app-replacement-result.json'
        self.write(path, (self.documents / (ref + '.json')).read_bytes())
        self.originals.insert(0, dict(path=str(path), data=raw))
        prior = json.loads((self.documents / (app['verification_sha256'] + '.json')).read_bytes())
        prior.update(receipt=ref, verified_utc=when)
        app.update(source_sha=source, image=image, container_id=cid, receipt=ref,
                   verification_sha256=self.store(prior))
        final['accepted_utc'] = when
        self.images[image] = dict(Id=image, Config={'Labels':{evidence.REVISION:source}})
        self.live['/WeKnora-app'] = dict(Id=cid, Image=image, State={'Running':True})
        self.bundle['releases'].insert(0, self.store(final))
        self.timeline.insert(0, dict(self.timeline[0], app=ref))
        self.write(self.journal, json.dumps(dict(host='test', legacy_current=self.bundle['legacy_current'],
                                                 receipts=self.timeline)).encode())
        hold = self.historical_hold(1)
        collision = dict(source_sha='3'*40, finished=1578128400,
                         images={part:item['image'] for part, item in hold['components'].items()})
        self.bootstrap(collision=collision)

    def test_legacy_pair_guard_applies_to_normalized_proof(self):
        source = self.groups[1]['source_sha']
        pair = self.groups[1]['images']
        raw = dict(source_sha=source, passed=True, production_changed=True,
                   started_utc='2020-01-01T00:00:00Z', finished_utc='2020-01-01T01:00:00Z',
                   runtime={'image':pair['app']}, frontend_runtime={'image':pair['frontend'], 'source_revision':source},
                   pair=dict(source_sha=source, app_source_revision=source, frontend_source_revision=source,
                             frontend_static_verified=True, app_image=pair['app'], frontend_image=pair['frontend']),
                   provenance=dict(candidate_sha=source, app_image=pair['app'], frontend_image=pair['frontend']))
        rows = [dict(data=raw, path='normalized')]
        with self.assertRaisesRegex(ValueError, 'protection-only pair conflicts with legacy rollback evidence'):
            retention.choose_groups(rows, self.images, pair, 0,
                                    protection_only_pairs={(pair['app'], pair['frontend'])})

    def test_empty_component_acceptance_report_rejected(self):
        def replace_report(final):
            item = final['components']['app']
            proof = json.loads((self.documents / (item['verification_sha256'] + '.json')).read_bytes())
            proof['report_sha256'] = self.store(b' \t\r\n', '.report')
            item['verification_sha256'] = self.store(proof)
        self.change_component(replace_report)
        with self.assertRaisesRegex(ValueError, 'empty or invalid evidence report'):
            self.admit()

    def bootstrap_report(self, raw, refusal=None, *, attachment=False):
        self.frontend_event()
        if attachment:
            self.historical_hold(attachment=raw)
        else:
            def replace_report(final):
                item = final['components']['app']
                proof = json.loads((self.documents / (item['verification_sha256'] + '.json')).read_bytes())
                proof['report_sha256'] = self.store(raw, '.report')
                item['verification_sha256'] = self.store(proof)
            self.change_component(replace_report)
        self.bootstrap(report_refusal=refusal)

    def test_report_text_refusal_keeps_configuration_and_stops_before_plan(self):
        for raw, reason in (
            (bytes.fromhex('c2a0e38080'), 'empty or invalid evidence report'),
            (bytes.fromhex('efbbbf200a'), 'empty or invalid evidence report'),
            ('\u200b\u2060'.encode(), 'empty or invalid evidence report'),
            ('真实文本\u200b'.encode(), 'empty or invalid evidence report'),
            (b'invalid-\xff-utf8', 'invalid evidence report text'),
        ):
            for attachment in (False, True):
                with self.subTest(raw=raw, attachment=attachment):
                    case = ComponentTests()
                    try:
                        case.setUp()
                        case.bootstrap_report(raw, reason, attachment=attachment)
                    finally:
                        case.doCleanups()

    def test_chinese_business_report_and_inventory_attachment_with_optional_bom(self):
        text = '独立中文证明，保留原字节。\n'.encode()
        for raw in (text, bytes.fromhex('efbbbf') + text):
            for attachment in (False, True):
                with self.subTest(raw=raw, attachment=attachment):
                    case = ComponentTests()
                    try:
                        case.setUp()
                        case.bootstrap_report(raw, attachment=attachment)
                        source = case.documents / (evidence.sha256(raw) + '.report')
                        self.assertEqual(source.read_bytes(), raw)
                    finally:
                        case.doCleanups()

    def test_history_only_requires_two_accepted_rollbacks(self):
        self.historical_hold(1)
        with self.assertRaisesRegex(ValueError, 'accepted component rollback depth'):
            self.admit()

    def test_history_only_cannot_be_current(self):
        self.frontend_event()
        self.historical_hold(0)
        with self.assertRaisesRegex(ValueError, 'historical protection only'):
            self.admit()

    def test_history_only_requires_inventory_and_explicit_assets(self):
        self.frontend_event()
        self.historical_hold(with_inventory=False)
        with self.assertRaises(FileNotFoundError):
            self.admit()
        with self.subTest('incomplete inventory'):
            ref = self.bundle['releases'][2]
            held = json.loads((self.documents / (ref + '.json')).read_bytes())
            held['retention_inventory_sha256'] = self.protection_inventory(held['components'], complete=False)
            self.bundle['releases'][2] = self.store(held)
            self.pin()
            with self.assertRaisesRegex(ValueError, 'historical protection inventory'):
                self.admit()
            held['retention_inventory_sha256'] = self.protection_inventory(
                held['components'], extra_images=['sha256:'+'a'*64])
            self.bundle['releases'][2] = self.store(held)
            self.pin()
        with self.assertRaisesRegex(ValueError, 'historical protection not in config'):
            self.admit()

    def test_history_only_cannot_omit_original_or_its_image(self):
        self.frontend_event()
        hold = self.historical_hold()
        image = hold['components']['app']['image']
        saved = self.images.pop(image)
        with self.assertRaisesRegex(ValueError, 'image revision or conflict'):
            self.admit()
        self.images[image] = saved
        del self.originals[2]
        with self.assertRaisesRegex(ValueError, 'originals incomplete'):
            self.admit()

    def test_history_only_missing_or_rewritten_event_rejected(self):
        self.frontend_event()
        self.historical_hold()
        del self.bundle['releases'][2]
        self.pin()
        with self.assertRaisesRegex(ValueError, 'deployment history incomplete'):
            self.admit()

    def test_v2_rejects_history_only(self):
        self.frontend_event()
        self.historical_hold()
        self.bundle['format'] = 'component-chain-v2'
        self.pin()
        with self.assertRaisesRegex(ValueError, 'historical protection only'):
            self.admit()

    def test_v3_transition_cannot_remove_protection_or_downgrade(self):
        self.frontend_event()
        self.historical_hold()
        old = self.bundle
        with self.assertRaisesRegex(ValueError, 'history must only prepend'):
            evidence.check_transition(self.config, self.config, old,
                                      dict(old, releases=old['releases'][:2] + old['releases'][3:]))
        with self.assertRaisesRegex(ValueError, 'format downgrade'):
            evidence.check_transition(self.config, self.config, old, dict(old, format='component-chain-v2'))

    def test_history_only_inventory_byte_drift_fails_cas(self):
        self.frontend_event()
        hold = self.historical_hold()
        self.bootstrap(fault='hold_inventory', bad_inventory=hold['retention_inventory_sha256'])

    def test_native_frontend_disk_payload_bootstrap(self):
        path = self.frontend_event()
        self.assertTrue(evidence.WRITE_DIAGNOSTICS.isdisjoint(json.loads(path.read_bytes())))
        self.assertEqual(evidence.sha256(path.read_bytes()), self.timeline[0]['frontend'])
        self.assertEqual(len(self.admit()[0]), 4)
        self.bootstrap()

    def test_stdout_without_original_rejected(self):
        path = self.frontend_event()
        path.rename(self.release / 'stdout.json')
        self.originals.pop(0)
        with self.assertRaisesRegex(ValueError, 'originals incomplete'):
            self.admit()

    def test_stdout_flags_rejected_even_with_matching_hash(self):
        self.frontend_event(receipt_written=True, shared_receipt_written=True)
        with self.assertRaisesRegex(ValueError, 'replacement receipt'):
            self.admit()

    def test_native_failure_rejected_even_with_approval(self):
        self.frontend_event(passed=False)
        with self.assertRaisesRegex(ValueError, 'replacement receipt'):
            self.admit()

    def test_native_success_needs_independent_approval(self):
        self.frontend_event(approved=False)
        with self.assertRaisesRegex(ValueError, 'component verification'):
            self.admit()

    def test_native_original_byte_drift_rejected(self):
        path = self.frontend_event()
        self.write(path, path.read_bytes() + b' ')
        with self.assertRaisesRegex(ValueError, 'unbound deployment receipt'):
            self.admit()

    def test_native_conflicting_copy_rejected(self):
        self.frontend_event()
        other = dict(self.originals[0]['data'], frontend=dict(id='a'*64, image='sha256:'+'e'*64))
        path = self.release / 'other-replacement-result.json'
        self.write(path, json.dumps(other).encode())
        with self.assertRaisesRegex(ValueError, 'unbound deployment receipt'):
            self.admit([dict(path=str(path), data=other)])

    def test_reused_frontend_conflicting_copy_rejected(self):
        other = dict(self.originals[-1]['data'], frontend=dict(id='a'*64, image='sha256:'+'f'*64))
        path = self.release / 'conflict-replacement-result.json'
        self.write(path, json.dumps(other).encode())
        with self.assertRaisesRegex(ValueError, 'conflicting deployment event'):
            self.admit([dict(path=str(path), data=other)])

    def test_promoted_original_preserves_inode_check(self):
        path = self.frontend_event()
        watched = evidence.Evidence()
        raw = watched.read(path, private=False)
        watched.read(path)
        path.rename(self.release / 'held')
        self.write(path, raw)
        with self.assertRaisesRegex(ValueError, 'file identity'):
            watched.unchanged()

    def test_native_duplicate_copy_rejected(self):
        original = self.frontend_event()
        path = self.release / 'copy-replacement-result.json'
        self.write(path, original.read_bytes())
        with self.assertRaisesRegex(ValueError, 'ambiguous deployment original'):
            self.admit([dict(path=str(path), data=json.loads(path.read_bytes()))])

    def test_native_bad_json_blocks_bootstrap(self):
        self.bootstrap('bad_native')

    def test_mounted_native_blocks_bootstrap(self):
        self.bootstrap('native_mount')

    def test_split_reuses_unchanged_frontend_and_keeps_legacy(self):
        selected, dirs, bundle = self.admit()
        self.assertEqual(len(selected), 3)
        self.assertEqual(selected[0]['component_sources'], {'app':'3'*40, 'frontend':'f'*40})
        self.assertEqual(bundle['legacy_groups'], self.groups)
        self.assertIn(self.release, dirs)

    def test_receipt_pending_is_distinct_from_independent_acceptance(self):
        selected, _, _ = self.admit()
        self.assertTrue(selected)
        self.change_component(lambda f: f.update(pair_verified=False))
        with self.assertRaisesRegex(ValueError, 'final acceptance'):
            self.admit()

    def test_tampered_digest_rejected(self):
        path = self.documents / (self.config['component_release_sha256'] + '.json')
        path.write_bytes(path.read_bytes() + b' ')
        with self.assertRaisesRegex(ValueError, 'hash mismatch'):
            self.admit()

    def test_duplicate_json_fields_rejected(self):
        with self.assertRaisesRegex(ValueError, 'duplicate JSON'):
            evidence.parse(b'{"pin":1,"pin":2}')

    def test_duplicate_pair_rejected_even_with_new_final_digest(self):
        ref = self.bundle['releases'][0]
        final = json.loads((self.documents / (ref + '.json')).read_bytes())
        final['accepted_utc'] = '2020-01-03T01:59:00Z'
        self.bundle['releases'].insert(1, self.store(final))
        self.pin()
        with self.assertRaisesRegex(ValueError, 'duplicate/ambiguous'):
            self.admit()

    def test_missing_current_image_rejected(self):
        self.images.pop(self.live['/WeKnora-app']['Image'])
        with self.assertRaisesRegex(ValueError, 'image revision'):
            self.admit()

    def test_missing_rollback_image_rejected(self):
        self.images.pop('sha256:' + '1'*64)
        with self.assertRaisesRegex(ValueError, 'image revision'):
            self.admit()

    def test_wrong_live_container_rejected(self):
        self.live['/WeKnora-app']['Id'] = '0'*64
        with self.assertRaisesRegex(ValueError, 'live identity'):
            self.admit()

    def test_wrong_frontend_at_app_replacement_rejected(self):
        def change(final):
            item = final['components']['app']
            receipt = json.loads((self.documents / (item['receipt'] + '.json')).read_bytes())
            receipt['frontend_revision'] = 'e'*40
            item['receipt'] = self.store(receipt)
            proof = json.loads((self.documents / (item['verification_sha256'] + '.json')).read_bytes())
            proof['receipt'] = item['receipt']
            item['verification_sha256'] = self.store(proof)
        self.change_component(change)
        with self.assertRaisesRegex(ValueError, 'frontend at app replacement'):
            self.admit()

    def test_scanned_conflict_and_consistent_reuse(self):
        raw = dict(source_sha='3'*40, images={'app':'sha256:' + '3'*64})
        self.admit([{'data':raw}])
        raw['runtime'] = {'app':{'image':'sha256:' + '9'*64}}
        with self.assertRaisesRegex(ValueError, 'scanned receipt conflict'):
            self.admit([{'data':raw}])

    def test_extra_protection_drift_rejected(self):
        self.config['extra_protected_images'].append('sha256:'+'9'*64)
        with self.assertRaisesRegex(ValueError, 'protection drift'):
            self.admit()

    def test_shallow_chain_rejected(self):
        self.bundle['releases'].pop()
        self.pin()
        with self.assertRaisesRegex(ValueError, 'rollback depth'):
            self.admit()

    def test_original_recheck_rejects_mutation(self):
        watched = evidence.Evidence()
        path = self.documents / (self.config['component_release_sha256'] + '.json')
        watched.read(path)
        self.write(path, b'{}')
        with self.assertRaisesRegex(ValueError, 'original changed'):
            watched.unchanged()

    def test_same_lock_blocks_update_and_cleanup_before_execution(self):
        state = self.root / 'state'
        with evidence.execution_lock(state):
            with self.assertRaises((OSError, BlockingIOError)):
                with evidence.execution_lock(state):
                    self.fail('same execution lock was acquired twice')
            with patch.object(retention, 'docker_containers') as execute, patch.object(sys, 'argv', ['retention', '--state-dir', str(state)]):
                with self.assertRaises((OSError, BlockingIOError)):
                    retention.main()
                with self.assertRaises((OSError, BlockingIOError)):
                    retention.execute(self.root / 'absent.json', state, apply=True)
                execute.assert_not_called()
            config_path = self.root / 'config.json'
            self.write(config_path, b'{}')
            with patch.object(retention, 'validate_update') as validate:
                with self.assertRaises((OSError, BlockingIOError)):
                    evidence.update_config(config_path, evidence.sha256(b'{}'), b'{}', state, validate)
                validate.assert_not_called()

    def test_first_failure_emitted_before_state_write_failure(self):
        path = self.root / 'config.json'
        self.write(path, json.dumps(self.config).encode())
        output = io.StringIO()
        with ExitStack() as stack:
            stack.enter_context(patch.object(sys, 'argv', ['retention', '--config', str(path), '--state-dir', str(self.root / 'state')]))
            stack.enter_context(patch.object(sys, 'stderr', output))
            stack.enter_context(patch.object(retention, 'docker_containers', side_effect=ValueError('component admission: synthetic first error')))
            stack.enter_context(patch.object(retention, 'atomic_json', side_effect=PermissionError('synthetic readonly state')))
            with self.assertRaises(PermissionError):
                retention.main()
        first = json.loads(output.getvalue().splitlines()[0])
        self.assertEqual(first['reason'], 'component admission: synthetic first error')

    def test_original_failure_stops_before_plan_or_deletion(self):
        watched = evidence.Evidence()
        watched.read(self.documents / (self.config['component_release_sha256'] + '.json'))
        with ExitStack() as stack:
            containers = [dict(c, Name=name, Mounts=[]) for name,c in self.live.items()]
            self.images.pop('sha256:'+'1'*64)
            stack.enter_context(patch.object(retention, 'docker_containers', return_value=containers))
            stack.enter_context(patch.object(retention, 'healthy'))
            stack.enter_context(patch.object(retention, 'docker_images', return_value=self.images))
            stack.enter_context(patch.object(retention, 'process_usage', return_value=(set(), [])))
            stack.enter_context(patch.object(retention, 'walk_managed', return_value=[]))
            stack.enter_context(patch.object(evidence.socket, 'gethostname', return_value='test'))
            plan = stack.enter_context(patch.object(retention, 'archive_candidate'))
            # A missing rollback image is an admission failure, so neither a
            # candidate nor a Docker image deletion can be attempted.
            docker = stack.enter_context(patch.object(retention.subprocess, 'run'))
            with self.assertRaisesRegex(ValueError, 'image revision'):
                path = self.root / 'config.json'
                self.write(path, json.dumps(self.config).encode())
                retention.execute(path, self.root / 'state', apply=True)
            plan.assert_not_called()
            docker.assert_not_called()

    def test_symlink_and_hardlink_private_evidence_rejected(self):
        original = self.documents / (self.config['component_release_sha256'] + '.json')
        hard = self.documents / 'hard.json'
        os.link(original, hard)
        with self.assertRaisesRegex(ValueError, 'unsafe evidence'):
            evidence.private_bytes(original)
        try:
            link = self.documents / 'link.json'
            link.symlink_to(original)
        except OSError:
            self.skipTest('symlink creation unavailable; hardlink check passed')
        with self.assertRaises(ValueError):
            evidence.private_bytes(link)

    @unittest.skipUnless(os.name == 'posix', 'requires POSIX ownership/modes')
    def test_nonprivate_evidence_permissions_rejected(self):
        path = self.documents / (self.config['component_release_sha256'] + '.json')
        path.chmod(0o644)
        with self.assertRaisesRegex(ValueError, 'root0600'):
            evidence.private_bytes(path)

    def test_history_removal_and_reordering_rejected(self):
        for change in ('remove', 'reorder', 'legacy', 'directory'):
            with self.subTest(change=change):
                candidate = json.loads(json.dumps(self.bundle))
                if change == 'remove': candidate['releases'].pop()
                if change == 'reorder': candidate['releases'].reverse()
                if change == 'legacy': candidate['legacy_groups'].pop()
                if change == 'directory': candidate['legacy_dirs'].pop()
                with self.assertRaises(ValueError):
                    evidence.check_transition(self.config, self.config, self.bundle, candidate)

    def test_prepend_allowed_but_extra_protection_removal_denied(self):
        new_bundle = dict(self.bundle, releases=['new'] + self.bundle['releases'])
        evidence.check_transition(self.config, self.config, self.bundle, new_bundle)
        old = dict(self.config, extra_protected_paths=[str(self.release)])
        with self.assertRaisesRegex(ValueError, 'protection set shrank'):
            evidence.check_transition(old, self.config, self.bundle, new_bundle)

    def test_config_changes_other_than_pin_or_protection_refused(self):
        for key, value in [('backup_days', 1), ('scan_roots', []), ('derived_pair_bundle', {'sha256':'0'*64}),
                           ('initial_component_history', {'mcp':[]})]:
            with self.subTest(key=key), self.assertRaisesRegex(ValueError, 'unrelated config'):
                evidence.check_transition(self.config, dict(self.config, **{key:value}), self.bundle, self.bundle)

    def test_config_cas_and_original_cas(self):
        config_path = self.root / 'config.json'
        before = json.dumps({k:v for k,v in self.config.items() if k != 'component_release_sha256'}).encode()
        proposed = json.dumps(self.config).encode()
        self.write(config_path, before)
        def validate(old, new, watched):
            watched.read(self.documents / (new['component_release_sha256'] + '.json'))
            return None, self.bundle
        with self.assertRaisesRegex(ValueError, 'config CAS mismatch'):
            evidence.update_config(config_path, '0'*64, proposed, self.root / 'state', validate)
        self.assertEqual(config_path.read_bytes(), before)
        result = evidence.update_config(config_path, evidence.sha256(before), proposed, self.root / 'state', validate)
        self.assertEqual(result, evidence.sha256(proposed))
        self.assertEqual(config_path.read_bytes(), proposed)

    def test_changed_original_prevents_config_replace(self):
        config_path = self.root / 'config.json'
        before = json.dumps({k:v for k,v in self.config.items() if k != 'component_release_sha256'}).encode()
        self.write(config_path, before)
        watched_path = self.documents / (self.config['component_release_sha256'] + '.json')
        def validate(old, new, watched):
            watched.read(watched_path)
            self.write(watched_path, b'{}')
            return None, self.bundle
        with self.assertRaisesRegex(ValueError, 'original changed'):
            evidence.update_config(config_path, evidence.sha256(before), json.dumps(self.config).encode(),
                                   self.root / 'state', validate)
        self.assertEqual(config_path.read_bytes(), before)

    def test_proposal_file_drift_keeps_original(self):
        path, proposal = self.root / 'current', self.root / 'proposal'
        before = json.dumps({k:v for k,v in self.config.items() if k != 'component_release_sha256'}).encode()
        self.write(path, before)
        self.write(proposal, json.dumps(self.config).encode())

        def validate(old, new, watched):
            self.write(proposal, b'{}')
            return None, self.bundle

        with self.assertRaisesRegex(ValueError, 'original changed'):
            evidence.update_config(path, evidence.sha256(before), proposal, self.root / 'state', validate)
        self.assertEqual(path.read_bytes(), before)

    def test_protected_directory_replaced(self):
        watched = evidence.Evidence()
        retention.observe_objects(watched, [self.release])
        self.release.rename(self.root / 'moved')
        self.release.mkdir()
        with self.assertRaisesRegex(ValueError, 'protected object'):
            retention.observe_objects(watched, [self.release])

    def test_directory_mode_rejected(self):
        if os.name == 'posix':
            self.documents.chmod(0o777)
            with self.assertRaisesRegex(ValueError, 'unsafe directory owner/mode'):
                evidence.private_directory(self.documents)
        else:
            with self.assertRaisesRegex(ValueError, 'directory required'):
                evidence.private_directory(self.journal)

    def test_mount_masks_rollback_in_update(self):
        self.bootstrap('mounted')

    def test_missing_from_both_journal_and_chain(self):
        extra = dict(self.originals[1]['data'], finished_utc='2020-01-02T12:00:00Z')
        path = self.release / 'deploy-status.json'
        self.write(path, json.dumps(extra).encode())
        with self.assertRaisesRegex(ValueError, 'unbound deployment receipt'):
            self.admit([dict(path=str(path), data=extra)])

    def test_missing_first_transition(self):
        self.groups[0]['images']['frontend'] = 'sha256:'+'d'*64
        self.write(self.journal, json.dumps(dict(host='test', legacy_current=self.groups[0]['images'],
                                                 receipts=self.timeline)).encode())
        self.pin()
        with self.assertRaisesRegex(ValueError, 'transition from anchor'):
            self.admit()

    def test_missing_original_receipt(self):
        self.originals.pop()
        with self.assertRaisesRegex(ValueError, 'originals incomplete'):
            self.admit()

    def test_scanned_input_bound(self):
        path = self.root / 'deploy-status.json'
        self.write(path, b'x' * (2 * 1024**2 + 1))
        with self.assertRaisesRegex(ValueError, 'unsafe scanned receipt'):
            evidence.Evidence().read(path, private=False)

    def test_fsync_failure_cleans_exclusive_candidate(self):
        path = self.root / 'current'
        before = json.dumps({k:v for k,v in self.config.items() if k != 'component_release_sha256'}).encode()
        self.write(path, before)
        with patch.object(os, 'fsync', side_effect=OSError('sync failed')), self.assertRaises(OSError):
            evidence.update_config(path, evidence.sha256(before), json.dumps(self.config).encode(),
                                   self.root / 'state', lambda *args: (None, self.bundle))
        self.assertEqual(path.read_bytes(), before)
        self.assertFalse(list(self.root.glob('.current.*.tmp')))

    def test_private_input_cap(self):
        path = self.root / 'private'
        self.write(path, b'x' * 262144)
        self.assertEqual(len(evidence.private_bytes(path)), 262144)
        self.write(path, b'x' * 262145)
        with self.assertRaisesRegex(ValueError, 'unsafe evidence'):
            evidence.private_bytes(path)

    def test_unlisted_middle_release_denied_at_bootstrap(self):
        journal = json.loads(self.journal.read_bytes())
        journal['receipts'].insert(1, dict(self.timeline[0], app='a'*64))
        self.write(self.journal, json.dumps(journal).encode())
        with self.assertRaisesRegex(ValueError, 'history incomplete'):
            self.admit()

    def test_scanned_tree_conflict(self):
        raw = dict(source_sha='3'*40, source_tree='c'*40, images={'app':'sha256:'+'3'*64})
        with self.assertRaisesRegex(ValueError, 'tree conflict'):
            self.admit([{'data':raw}])

    def test_stale_programmatic_dict_rejected(self):
        with patch.object(retention, 'docker_containers') as docker, self.assertRaises(TypeError):
            retention.execute(self.config, self.root / 'state', apply=True)
        docker.assert_not_called()

    def test_receipt_added_after_candidate_fsync(self):
        self.bootstrap('receipt')

    def test_image_changed_after_candidate_fsync(self):
        self.bootstrap('image')

    def test_extra_path_changed_after_candidate_fsync(self):
        self.bootstrap('path')

    def test_full_synthetic_bootstrap_cas_keeps_original_legacy_selection(self):
        self.bootstrap()

    def bootstrap(self, fault=None, *, preview_holds=None, bad_inventory=None, collision=None,
                  report_refusal=None):
        extra = self.root / 'protected'
        extra.mkdir()
        self.config['extra_protected_paths'].append(str(extra))
        self.bundle['protection_sha256'] = evidence.protection_hash(self.config)
        old_pin = dict(path='synthetic-only', sha256='a'*64)
        self.config['derived_pair_bundle'] = old_pin
        self.bundle['legacy_pin'] = old_pin['sha256']
        self.pin()
        if preview_holds:
            self.config.update(staging_grace_hours=48, max_delete_files=10,
                               max_delete_archive_bytes=2**20, max_delete_images=10)
        old = {k:v for k,v in self.config.items() if k != 'component_release_sha256'}
        paths = []
        if collision:
            self.groups.append(collision)
        for group in self.groups:
            path = self.release / group['source_sha'] / 'deploy-status.json'
            path.parent.mkdir()
            group['metadata'] = str(path)
            self.write(path, json.dumps(dict(source_sha=group['source_sha'], images=group['images'],
                                             finished=group['finished'], passed=True)).encode())
            paths.append(path)
        self.pin()
        anchor = dict(path=self.groups[0]['metadata'], data=json.loads(paths[0].read_bytes()))
        paths.extend(Path(r['path']) for r in self.originals)
        containers = [dict(c, Name=name, Mounts=[]) for name,c in self.live.items()]
        if fault == 'bad_native':
            self.write(paths[3], b'{')
        if fault == 'native_mount':
            containers[0]['Mounts'] = [{'Source':str(paths[3])}]
        if fault == 'mounted':
            containers[0]['Mounts'] = [{'Source':str(paths[2].parent)}]
        execute = retention.execute
        if preview_holds:
            for name, group in zip(('docreader','mcp'), self.groups[1:]):
                ident = group['images']['frontend']
                containers.append(dict(Id=name, Name='/WeKnora-'+name, Image=ident,
                                       State={'Running': True}, Config={}, Mounts=[]))
            for container in containers:
                container.setdefault('Config', {})
            for image in self.images.values():
                image.update(RepoTags=[], Created='2020-01-01T00:00:00Z')
        config_path = self.root / 'config.json'
        before = json.dumps(old).encode()
        self.write(config_path, before)
        with ExitStack() as stack:
            stack.enter_context(patch.object(evidence.socket, 'gethostname', return_value='test'))
            stack.enter_context(patch.object(retention, 'accepted_derived_record', return_value=(anchor, [self.release], {})))
            stack.enter_context(patch.object(retention, 'docker_containers', return_value=containers))
            stack.enter_context(patch.object(retention, 'docker_images', return_value=self.images))
            stack.enter_context(patch.object(retention, 'walk_managed', return_value=paths))
            stack.enter_context(patch.object(retention, 'healthy'))
            stack.enter_context(patch.object(retention, 'process_usage', return_value=(set(), [])))
            cleanup = stack.enter_context(patch.object(retention, 'execute'))
            if collision or report_refusal:
                rejected = report_refusal or 'protection-only pair conflicts with legacy rollback evidence'
                with self.assertRaisesRegex(ValueError, rejected):
                    evidence.update_config(config_path, evidence.sha256(before), json.dumps(self.config).encode(),
                                           self.root / 'state', retention.validate_update)
                self.assertEqual(config_path.read_bytes(), before)
                proposal = json.dumps(self.config).encode()
                self.write(config_path, proposal)
                with patch.object(retention, 'archive_candidate') as plan, (
                        patch.object(retention, 'run')) as docker:
                    with self.assertRaisesRegex(ValueError, rejected):
                        execute(config_path, self.root / 'state')
                    plan.assert_not_called()
                    docker.assert_not_called()
                self.assertEqual(config_path.read_bytes(), proposal)
                return
            if fault in ('mounted', 'native_mount', 'bad_native'):
                reason = {'mounted':'fewer than two', 'native_mount':'originals incomplete',
                          'bad_native':'property name'}[fault]
                with self.assertRaisesRegex(ValueError, reason):
                    evidence.update_config(config_path, evidence.sha256(before), json.dumps(self.config).encode(),
                                           self.root / 'state', retention.validate_update)
                self.assertEqual(config_path.read_bytes(), before)
                return
            if fault:
                sync = os.fsync
                def inject(fd):
                    sync(fd)
                    if fault == 'receipt':
                        added = self.root / 'deploy-status.json'
                        self.write(added, b'{}')
                        paths.append(added)
                    elif fault == 'image':
                        self.images['new'] = {'Id':'new'}
                    elif fault == 'hold_inventory':
                        self.write(self.documents / (bad_inventory + '.json'), b'{}')
                    else:
                        extra.rename(self.root / 'moved')
                with patch.object(os, 'fsync', side_effect=inject), self.assertRaisesRegex(
                        ValueError, {'receipt':'receipt inventory', 'image':'image inventory',
                                     'path':'target missing', 'hold_inventory':'original changed during admission'}[fault]):
                    evidence.update_config(config_path, evidence.sha256(before), json.dumps(self.config).encode(),
                                           self.root / 'state', retention.validate_update)
                self.assertEqual(config_path.read_bytes(), before)
                cleanup.assert_not_called()
                return
            updated = evidence.update_config(config_path, evidence.sha256(before), json.dumps(self.config).encode(),
                                              self.root / 'state', retention.validate_update)
            self.assertEqual(updated, evidence.sha256(config_path.read_bytes()))
            cleanup.assert_not_called()

            if preview_holds:
                held_image, external_archive = preview_holds
                in_release = self.release / 'held.dump'
                unrelated = self.root / 'unrelated.dump'
                for archive in (in_release, unrelated):
                    self.write(archive, b'PGDMP example')
                paths.extend((in_release, external_archive, unrelated))
                def run(*args):
                    if args[:3] == ('docker','image','inspect'):
                        return json.dumps([self.images[args[3]]]).encode()
                    self.assertEqual(args, ('docker','volume','ls','-q'))
                    return b'example'
                future = retention.time.time() + 40 * retention.DAY
                with patch.object(retention, 'run', run), patch.object(retention, 'storage', return_value=[]), (
                        patch.object(retention.time, 'time', return_value=future)), (
                        patch.object(retention, 'unlink_archive')) as unlink, (
                        patch.object(retention, 'retire_image')) as retire:
                    report = execute(config_path, self.root / 'state')
                self.assertEqual(len(report['historical_protection_groups']), 1)
                held_pair = report['historical_protection_groups'][0]['images']
                self.assertFalse(any(g['images'] == held_pair for g in report['selected_groups']))
                self.assertTrue(any(g['images']['frontend'] == held_pair['frontend']
                                    and g['images']['app'] != held_pair['app']
                                    and 'source_sha' in g for g in report['selected_groups']))
                output = io.StringIO()
                with patch.object(retention, 'execute', return_value=report), (
                        patch.object(sys, 'argv', ['retention'])), patch.object(sys, 'stdout', output), (
                        patch.object(retention.os, 'umask')):
                    retention.main()
                sources = json.loads(output.getvalue())['rollback_sources']
                self.assertNotIn(report['historical_protection_groups'][0]['component_sources'], sources)
                self.assertIn(self.groups[1]['source_sha'], sources)
                self.assertIn(held_image, report['protected_images'])
                self.assertNotIn(held_image, {entry['id'] for entry in report['image_plan']})
                self.assertEqual([entry['path'] for entry in report['archive_plan']], [str(unrelated)])
                unlink.assert_not_called()
                retire.assert_not_called()

    def test_legacy_adapter_cannot_be_silently_dropped(self):
        with self.assertRaisesRegex(ValueError, 'adapter required'):
            retention.accepted_derived_record({'derived_pair_bundle':{}}, {}, {}, [])

    def test_existing_paired_receipt_protocol_keeps_its_bindings(self):
        source = 'a'*40
        pair = self.groups[0]['images']
        raw = dict(source_sha=source, passed=True, production_changed=True,
                   started_utc='2020-01-01T00:00:00Z', finished_utc='2020-01-01T01:00:00Z',
                   runtime={'image':pair['app']}, frontend_runtime={'image':pair['frontend'], 'source_revision':source},
                   pair=dict(source_sha=source, app_source_revision=source, frontend_source_revision=source,
                             frontend_static_verified=True, app_image=pair['app'], frontend_image=pair['frontend']),
                   provenance=dict(candidate_sha=source, app_image=pair['app'], frontend_image=pair['frontend']))
        self.assertEqual(retention.normalize_paired_receipt(raw)['images'], pair)
        for key, value in [('automatic_rollback', True), ('images', pair), ('finished', 1)]:
            with self.subTest(key=key):
                self.assertIsNone(retention.normalize_paired_receipt(dict(raw, **{key:value})))
        raw['provenance']['frontend_image'] = 'different'
        self.assertIsNone(retention.normalize_paired_receipt(raw))

    def test_release_selection_keeps_all_frozen_legacy_groups(self):
        records = [{'path':g['metadata'], 'data':dict(source_sha=g['source_sha'], images=g['images'],
                    finished=g['finished'], passed=True)} for g in self.groups]
        with patch.object(evidence.socket, 'gethostname', return_value='test'):
            records.extend(self.originals)
            selected, _, _, _, _ = retention.release_selection(self.config, self.live, self.images, {},
                                                               records, evidence.Evidence())
            self.assertEqual(selected[-3:], self.groups)
            self.assertEqual(len(selected), 6)
            with self.assertRaisesRegex(ValueError, 'fewer than two'):
                retention.release_selection(self.config, self.live, self.images, {}, records[:2] + self.originals, evidence.Evidence())


class ProductionOwnershipTests(unittest.TestCase):
    # No fixture owner override in this class.
    def test_real_uid_policy(self):
        from types import SimpleNamespace
        self.assertTrue(evidence.root_owned(SimpleNamespace(st_uid=0)))
        self.assertFalse(evidence.root_owned(SimpleNamespace(st_uid=1001)))
        if os.name == 'posix':
            with tempfile.TemporaryDirectory() as tmp:
                directory = Path(tmp).resolve()
                path = directory / 'input'
                path.write_bytes(b'{}')
                path.chmod(0o600)
                if os.geteuid() != 0:
                    with self.assertRaisesRegex(ValueError, 'unsafe directory'):
                        evidence.private_directory(directory)
                    with self.assertRaisesRegex(ValueError, 'root0600'):
                        evidence.private_bytes(path)
                else:
                    self.assertEqual(evidence.private_directory(directory), directory)
                    self.assertEqual(evidence.private_bytes(path), b'{}')
                    path.chmod(0o644)
                    directory.chmod(0o777)
                    with self.assertRaisesRegex(ValueError, 'unsafe directory'):
                        evidence.private_directory(directory)
                    with self.assertRaisesRegex(ValueError, 'root0600'):
                        evidence.private_bytes(path)


if __name__ == '__main__':
    unittest.main()
