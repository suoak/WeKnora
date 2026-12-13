import importlib.util
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch
import json

spec = importlib.util.spec_from_file_location('alert', Path(__file__).with_name('knowhub_retention_alert.py'))
alert = importlib.util.module_from_spec(spec)
spec.loader.exec_module(alert)


class AlertTests(unittest.TestCase):
    def test_failure_and_timeout_detected(self):
        for result in ['exit-code', 'timeout', 'signal', 'oom-kill']:
            event = alert.detect({'Result': result, 'ActiveState': 'failed', 'InvocationID': 'id1', 'ExecMainStatus': '1'}, True, {}, 100)
            self.assertEqual(event['key'], 'failure:id1')

    def test_disabled_timer_and_missing_run_detected(self):
        self.assertEqual(alert.detect({'Result': 'success'}, False, {}, 100)['kind'], 'timer_disabled')
        self.assertEqual(alert.detect({'Result': 'success'}, True, {}, 100)['kind'], 'stale')

    def test_healthy_latest_run_not_a_failure(self):
        self.assertIsNone(alert.detect({'Result': 'success'}, True, {'apply': True, 'passed': True, 'finished': 90}, 100))

    def test_stale_over26hours_alerts(self):
        event = alert.detect({'Result': 'success'}, True, {'apply': True, 'passed': True, 'finished': 1}, 27 * 3600)
        self.assertEqual(event['kind'], 'stale')

    def test_durable_undelivered_failure_retried_and_deduplicated(self):
        state = alert.reconcile({}, {'key': 'failure:1', 'kind': 'failed'}, 1000)
        calls = []
        def offline(*args):
            calls.append(args)
            raise RuntimeError('secret URL must never appear in state')
        self.assertFalse(alert.attempt(state, {'provider': 'webhook'}, 1000, send=offline))
        self.assertNotIn('secret URL', json.dumps(state))
        self.assertFalse(alert.attempt(state, {}, 1100, send=offline))
        self.assertEqual(len(calls), 1)
        self.assertTrue(alert.attempt(state, {}, 1300, send=lambda *a: calls.append(a)))
        self.assertTrue(alert.attempt(state, {}, 1400, send=offline))
        self.assertEqual(len(calls), 2)

    def test_missing_destination_is_not_reported_as_delivered(self):
        state = alert.reconcile({}, {'key': 'failure:1', 'kind': 'failed'}, 1000)
        self.assertFalse(alert.attempt(state, None, 1000))
        self.assertEqual(state['incident']['delivery_error_type'], 'DestinationNotConfigured')
        self.assertEqual(state['incident']['delivered_at'], 0)

    def test_persistent_failure_reminded_after24hours(self):
        state = alert.reconcile({}, {'key': 'failure:1', 'kind': 'failed'}, 1000)
        calls = []
        sender = lambda *a: calls.append(a)
        alert.attempt(state, {}, 1000, send=sender)
        alert.attempt(state, {}, 1001, send=sender)
        alert.attempt(state, {}, 87400, send=sender)
        self.assertEqual(len(calls), 2)

    def test_recovery_includes_previously_undelivered_failure(self):
        state = alert.reconcile({}, {'key': 'failure:1', 'kind': 'failed'}, 1000)
        alert.reconcile(state, None, 1100)
        self.assertEqual(state['incident']['kind'], 'recovered')
        self.assertFalse(state['incident']['previous_failure_delivered'])

    def test_latest_apply_not_shadowed_by_later_dryrun(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / 'history').mkdir()
            alert.atomic(root / 'last-run.json', {'apply': False, 'passed': True})
            alert.atomic(root / 'history/20261213.json', {'apply': True, 'passed': False})
            self.assertFalse(alert.latest_applied(root)['passed'])

    def test_feishu_ack_failure_not_success(self):
        class Response:
            status = 200
            def __enter__(self):return self
            def __exit__(self, *a):pass
            def read(self, *a):return b'{"code":19021}'
        class Opener:
            def open(self, *a, **kw):return Response()
        with patch.object(alert.urllib.request, 'build_opener', return_value=Opener()):
            with self.assertRaisesRegex(RuntimeError, 'bot_rejected'):
                alert.deliver({'provider': 'feishu', 'webhook_url': 'https://example.invalid/hook'}, 'test', 1000)

    def test_feishu_signed_payload_and_ack(self):
        requests = []
        class Response:
            status = 200
            def __enter__(self):return self
            def __exit__(self, *a):pass
            def read(self, *a):return b'{"code":0}'
        class Opener:
            def open(self, req, **kw):requests.append(req);return Response()
        with patch.object(alert.urllib.request, 'build_opener', return_value=Opener()):
            alert.deliver({'provider': 'feishu', 'webhook_url': 'https://example.invalid/hook', 'signing_secret': 'fixture'}, 'test', 1000)
        payload = json.loads(requests[0].data)
        self.assertEqual(payload['timestamp'], '1000')
        self.assertTrue(payload['sign'])
        self.assertNotIn('fixture', requests[0].data.decode())

    def test_arbitrary_systemd_source_rejected(self):
        with self.assertRaises(ValueError):alert.unit_status('arbitrary.service')

    def test_application_auth_then_message_uses_only_selected_chat(self):
        requests = []
        class Response:
            status = 200
            def __init__(self, value):self.value = value
            def __enter__(self):return self
            def __exit__(self, *a):pass
            def read(self, *a):return json.dumps(self.value).encode()
        class Opener:
            def open(self, req, **kw):
                requests.append(req)
                if len(requests) == 1:return Response({'code': 0, 'tenant_access_token': 'fixture-token'})
                return Response({'code': 0, 'data': {'message_id': 'om_fixture'}})
        with patch.object(alert.urllib.request, 'build_opener', return_value=Opener()):
            receipt = alert.deliver({'provider': 'feishu_app', 'app_id': 'cli_fixture', 'app_secret': 'secret-fixture', 'receive_id_type': 'chat_id', 'receive_id': 'oc_selected'}, 'test', 1000)
        self.assertEqual(receipt['message_id'], 'om_fixture')
        self.assertEqual(receipt['chat_id'], 'oc_selected')
        self.assertEqual(json.loads(requests[1].data)['receive_id'], 'oc_selected')
        self.assertNotIn('secret-fixture', requests[1].data.decode())
        self.assertEqual(requests[1].get_header('Authorization'), 'Bearer fixture-token')

    def test_application_auth_failure_does_not_send_message(self):
        requests = []
        class Response:
            status = 200
            def __enter__(self):return self
            def __exit__(self, *a):pass
            def read(self, *a):return b'{"code":99991663}'
        class Opener:
            def open(self, req, **kw):requests.append(req);return Response()
        with patch.object(alert.urllib.request, 'build_opener', return_value=Opener()):
            with self.assertRaisesRegex(RuntimeError, 'rejected'):
                alert.deliver({'provider': 'feishu_app', 'app_id': 'cli_fixture', 'app_secret': 'secret-fixture', 'receive_id': 'oc_selected'}, 'test', 1000)
        self.assertEqual(len(requests), 1)

    def test_application_message_receipt_is_persisted_without_secret(self):
        state = alert.reconcile({}, {'key': 'probe:1', 'kind': 'probe'}, 1000)
        alert.attempt(state, {}, 1000, send=lambda *a: {'provider': 'feishu_app', 'message_id': 'om_fixture', 'chat_id': 'oc_selected', 'secret': 'never-persist'})
        self.assertEqual(state['incident']['delivery_receipt']['message_id'], 'om_fixture')
        self.assertNotIn('never-persist', json.dumps(state))


if __name__ == '__main__':
    unittest.main()
