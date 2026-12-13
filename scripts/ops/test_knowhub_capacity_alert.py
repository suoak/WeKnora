import importlib.util
import json
from pathlib import Path
import unittest

spec = importlib.util.spec_from_file_location('capacity_alert', Path(__file__).with_name('knowhub_capacity_alert.py'))
capacity = importlib.util.module_from_spec(spec)
spec.loader.exec_module(capacity)
G = capacity.GIB


def samples(root=30, sata=180):
    return {'root': {'path': '/', 'available_bytes': int(root * G), 'warning_bytes': 8 * G, 'release_floor_bytes': 6 * G}, 'sata': {'path': '/mnt/sata0', 'available_bytes': int(sata * G), 'warning_bytes': 20 * G, 'release_floor_bytes': 10 * G}}


class CapacityAlertTests(unittest.TestCase):
    def test_healthy_disks_send_nothing(self):
        state, sent = {}, []
        out = capacity.process(state, samples(), {}, 1000, send=lambda *a: sent.append(a))
        self.assertEqual(sent, [])
        self.assertTrue(out['delivery_ok'])

    def test_both_existing_thresholds_and_strict_boundary(self):
        for name, warning, floor in [('root', 8, 6), ('sata', 20, 10)]:
            bucket = {}
            capacity.update_disk(bucket, name, samples()[name] | {'available_bytes': warning * G}, 1000)
            self.assertNotIn('incident', bucket)
            capacity.update_disk(bucket, name, samples()[name] | {'available_bytes': warning * G - 1}, 1100)
            self.assertEqual(bucket['incident']['level'], 'warning')
            capacity.update_disk(bucket, name, samples()[name] | {'available_bytes': floor * G}, 1200)
            self.assertEqual(bucket['incident']['level'], 'warning')
            capacity.update_disk(bucket, name, samples()[name] | {'available_bytes': floor * G - 1}, 1300)
            self.assertEqual(bucket['incident']['level'], 'critical')

    def test_per_disk_dedup_and_critical_escalation(self):
        state, sent = {}, []
        send = lambda *a: sent.append(a)
        capacity.process(state, samples(root=7), {}, 1000, send=send)
        capacity.process(state, samples(root=7), {}, 1300, send=send)
        self.assertEqual(len(sent), 1)
        capacity.process(state, samples(root=5), {}, 1600, send=send)
        self.assertEqual(len(sent), 2)
        capacity.process(state, samples(root=5, sata=19), {}, 1900, send=send)
        self.assertEqual(len(sent), 3)

    def test_recovery_hysteresis_and_single_recovery_notice(self):
        state, sent = {}, []
        send = lambda *a: sent.append(a)
        capacity.process(state, samples(root=7), {}, 1000, send=send)
        capacity.process(state, samples(root=8.5), {}, 1300, send=send)
        self.assertEqual(len(sent), 1)
        capacity.process(state, samples(root=9), {}, 1600, send=send)
        self.assertEqual(len(sent), 2)
        self.assertEqual(state['disks']['root']['incident']['kind'], 'recovered')
        capacity.process(state, samples(), {}, 1900, send=send)
        self.assertEqual(len(sent), 2)

    def test_partial_improvement_is_not_recovery_or_a_new_warning(self):
        state, sent = {}, []
        send = lambda *a: sent.append(a)
        capacity.process(state, samples(sata=9), {}, 1000, send=send)
        capacity.process(state, samples(sata=15), {}, 1300, send=send)
        self.assertEqual(len(sent), 1)
        self.assertEqual(state['disks']['sata']['incident']['kind'], 'disk_low')
        self.assertEqual(state['disks']['sata']['incident']['level'], 'warning')

    def test_failed_delivery_persists_and_retries_after5minutes(self):
        state, sent, persisted = {}, [], []
        def fail(*a):
            sent.append(a)
            raise RuntimeError('secret-do-not-log')
        persist = lambda value: persisted.append(json.loads(json.dumps(value)))
        capacity.process(state, samples(root=7), {}, 1000, send=fail, persist=persist)
        self.assertEqual(persisted[0]['disks']['root']['incident']['attempts'], 0)
        capacity.process(state, samples(root=7), {}, 1100, send=fail)
        self.assertEqual(len(sent), 1)
        capacity.process(state, samples(root=7), {}, 1300, send=lambda *a: {'message_id': 'om_ok', 'chat_id': 'oc_selected'})
        self.assertEqual(state['disks']['root']['incident']['delivery_receipt']['message_id'], 'om_ok')
        self.assertNotIn('secret-do-not-log', json.dumps(state))

    def test_daily_reminder_for_persistent_pressure(self):
        state, sent = {}, []
        send = lambda *a: sent.append(a)
        capacity.process(state, samples(root=7), {}, 1000, send=send)
        capacity.process(state, samples(root=7), {}, 87400, send=send)
        self.assertEqual(len(sent), 2)

    def test_measurement_failure_does_not_clear_disk_incident(self):
        state = {}
        capacity.process(state, samples(root=7), {}, 1000, send=lambda *a: None)
        capacity.process(state, None, {}, 1300, send=lambda *a: None, error_type='FileNotFoundError')
        self.assertEqual(state['disks']['root']['incident']['kind'], 'disk_low')
        self.assertEqual(state['monitor']['incident']['kind'], 'failed')
        capacity.process(state, samples(root=7), {}, 1600, send=lambda *a: None)
        self.assertEqual(state['monitor']['incident']['kind'], 'recovered')

    def test_recovery_does_not_erase_undelivered_warning(self):
        state = {}
        capacity.process(state, samples(root=7), None, 1000)
        capacity.process(state, samples(), None, 1300)
        incident = state['disks']['root']['incident']
        self.assertEqual(incident['kind'], 'recovered')
        self.assertFalse(incident['previous_failure_delivered'])

    def test_missing_or_wrong_mount_sample_rejected(self):
        with self.assertRaises(ValueError):capacity.validate({'root': samples()['root']})
        with self.assertRaises(ValueError):capacity.validate(samples() | {'sata': samples()['root']})

    def test_probe_is_explicit_and_contains_real_sample_thresholds(self):
        text = capacity.render({'kind': 'probe', 'detected_at': 1000, 'samples': samples()})
        self.assertIn('演练', text)
        self.assertIn('未占满磁盘', text)
        self.assertIn('20 GiB', text)


if __name__ == '__main__':
    unittest.main()
