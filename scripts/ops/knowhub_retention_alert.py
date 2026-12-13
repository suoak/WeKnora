#!/usr/bin/env python3
# coding: utf-8
"""Retention failure delivery with durable retry, deduplication and stale-run checks."""
import argparse
import base64
import datetime as dt
import hashlib
import hmac
import json
import os
from pathlib import Path
import subprocess
import sys
import time
import urllib.parse
import urllib.request

UNITS = {'knowhub-retention.service', 'knowhub-retention-alert-probe.service'}


def atomic(path, data):
    path = Path(path)
    temporary = path.with_name(path.name + '.tmp')
    if path.is_symlink() or temporary.is_symlink():
        raise ValueError('state_symlink')
    with temporary.open('w') as f:
        json.dump(data, f, indent=2)
        f.flush()
        os.fsync(f.fileno())
    os.replace(temporary, path)


def read(path, default=None):
    path = Path(path)
    if not path.exists():
        return default
    if path.is_symlink() or path.stat().st_size > 2 * 1024**2:
        raise ValueError('unsafe_state')
    return json.loads(path.read_text())


def settings(path):
    path = Path(path)
    if not path.exists():
        return None
    if path.stat().st_mode & 0o077 or path.stat().st_uid != 0:
        raise ValueError('alert_config_must_be_root_private')
    value = read(path)
    if value.get('provider') == 'feishu_app':
        if not value.get('app_id', '').startswith('cli_') or not value.get('app_secret'):
            raise ValueError('feishu_app_credentials_required')
        if value.get('receive_id_type') != 'chat_id' or not value.get('receive_id', '').startswith('oc_'):
            raise ValueError('explicit_feishu_chat_required')
        return value
    url = urllib.parse.urlsplit(value.get('webhook_url', ''))
    if url.scheme != 'https' or not url.hostname or url.username or url.password:
        raise ValueError('https_webhook_required')
    if value.get('provider') not in ('feishu', 'webhook'):
        raise ValueError('unsupported_alert_provider')
    return value


def unit_status(unit):
    if unit not in UNITS:
        raise ValueError('unexpected_source_unit')
    p = subprocess.run(['systemctl', 'show', unit, '--property=Result,ExecMainStatus,ActiveState,InvocationID,ExecMainStartTimestampMonotonic'], capture_output=True, text=True, timeout=15)
    if p.returncode:
        raise RuntimeError('unit_status_unavailable')
    return dict(line.split('=', 1) for line in p.stdout.splitlines() if '=' in line)


def latest_applied(state_dir):
    recent = read(Path(state_dir) / 'last-run.json', {})
    if recent.get('apply'):
        return recent
    files = sorted((Path(state_dir) / 'history').glob('*.json'), reverse=True)
    for path in files[:1000]:
        value = read(path, {})
        if value.get('apply'):
            return value
    return {}


def detect(status, timer_enabled, last, now, stale_seconds=26 * 3600):
    if status.get('ActiveState') not in ('active', 'activating') and status.get('Result', 'success') != 'success':
        invocation = status.get('InvocationID') or status.get('ExecMainStartTimestampMonotonic') or str(last.get('started', 0))
        return {'key': 'failure:' + invocation, 'kind': 'failed', 'result': status.get('Result'), 'exit_status': status.get('ExecMainStatus')}
    if not timer_enabled:
        return {'key': 'timer-disabled', 'kind': 'timer_disabled'}
    if last.get('apply') and last.get('passed') is False:
        return {'key': 'run:' + str(last.get('started')), 'kind': 'failed', 'error_type': last.get('error_type', 'Unknown')}
    if not last.get('finished') or now - last['finished'] > stale_seconds:
        return {'key': 'stale:' + str(last.get('finished', 0)), 'kind': 'stale'}
    return None


def reconcile(state, event, now):
    current = state.get('incident')
    if event:
        if not current or current['key'] != event['key']:
            state['incident'] = {**event, 'detected_at': now, 'attempts': 0, 'last_attempt': 0, 'delivered_at': 0}
    elif current and current['kind'] not in ('recovered', 'probe'):
        state['incident'] = {'key': 'recovered:' + current['key'], 'kind': 'recovered', 'previous_failure_detected_at': current['detected_at'], 'previous_failure_delivered': bool(current.get('delivered_at')), 'detected_at': now, 'attempts': 0, 'last_attempt': 0, 'delivered_at': 0}
    return state


def message(incident):
    stamp = dt.datetime.fromtimestamp(incident['detected_at'], dt.timezone(dt.timedelta(hours=8))).isoformat()
    titles = {'failed': '生产定期清理失败', 'timer_disabled': '生产清理定时器未启用', 'stale': '生产清理超过26小时无完成记录', 'recovered': '生产定期清理已恢复', 'probe': '清理失败告警演练（不会删除文件或重启应用）'}
    text = '[KnowHub 告警] ' + titles[incident['kind']] + '\n时间：' + stamp
    if incident['kind'] == 'failed':
        text += '\nsystemd结果：' + str(incident.get('result', '检查失败')) + '；退出码：' + str(incident.get('exit_status', '未知'))
    if incident['kind'] == 'recovered' and not incident.get('previous_failure_delivered'):
        text += '\n此前失败通知未送达；失败事件已持久化，当前检查已恢复。'
    return text + '\n定位：journalctl -u knowhub-retention.service --since today\n记录：/var/lib/knowhub-retention/last-run.json'


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def deliver(config, text, now):
    if config['provider'] == 'feishu_app':
        opener = urllib.request.build_opener(NoRedirect())
        def post(url, body, headers=None):
            request = urllib.request.Request(url, data=json.dumps(body, ensure_ascii=False).encode(), headers={'Content-Type': 'application/json', **(headers or {})}, method='POST')
            with opener.open(request, timeout=10) as response:
                if not 200 <= response.status < 300:
                    raise RuntimeError('application_delivery_http_failed')
                raw = response.read(65537)
                if len(raw) > 65536:
                    raise ValueError('application_delivery_response_too_large')
                result = json.loads(raw)
                if result.get('code') != 0:
                    raise RuntimeError('application_api_rejected_request')
                return result
        auth = post('https://open.feishu.cn/open-apis/auth/v3/tenant_access_token/internal', {'app_id': config['app_id'], 'app_secret': config['app_secret']})
        token = auth.get('tenant_access_token')
        if not isinstance(token, str) or not token:
            raise RuntimeError('application_token_missing')
        # Stable on retries, renewed for daily reminders; no desktop token cache.
        key = hashlib.sha256((config['receive_id'] + text + str(int(now) // 86400)).encode()).hexdigest()[:32]
        ack = post('https://open.feishu.cn/open-apis/im/v1/messages?receive_id_type=chat_id', {'receive_id': config['receive_id'], 'msg_type': 'text', 'content': json.dumps({'text': text}, ensure_ascii=False), 'uuid': key}, {'Authorization': 'Bearer ' + token})
        message_id = ack.get('data', {}).get('message_id')
        if not message_id:
            raise RuntimeError('application_message_receipt_missing')
        return {'provider': 'feishu_app', 'message_id': message_id, 'chat_id': config['receive_id']}
    if config['provider'] == 'feishu':
        payload = {'msg_type': 'text', 'content': {'text': text}}
        if config.get('signing_secret'):
            timestamp = str(int(now))
            key = (timestamp + '\n' + config['signing_secret']).encode()
            payload.update(timestamp=timestamp, sign=base64.b64encode(hmac.new(key, b'', hashlib.sha256).digest()).decode())
    else:
        payload = {'service': 'knowhub-retention', 'message': text, 'timestamp': int(now)}
    headers = {'Content-Type': 'application/json', **config.get('headers', {})}
    request = urllib.request.Request(config['webhook_url'], data=json.dumps(payload, ensure_ascii=False).encode(), headers=headers, method='POST')
    opener = urllib.request.build_opener(NoRedirect())
    with opener.open(request, timeout=10) as response:
        if not 200 <= response.status < 300:
            raise RuntimeError('delivery_http_failed')
        raw = response.read(65537)
        if len(raw) > 65536:
            raise ValueError('delivery_response_too_large')
        if config['provider'] == 'feishu':
            ack = json.loads(raw)
            if ack.get('code', ack.get('StatusCode')) != 0:
                raise RuntimeError('bot_rejected_message')


def attempt(state, config, now, send=deliver, retry_seconds=300, reminder_seconds=86400, render=message):
    incident = state.get('incident')
    if not incident:
        return True
    delivered = incident.get('delivered_at', 0)
    if delivered and (incident['kind'] in ('probe', 'recovered') or now - delivered < reminder_seconds):
        return True
    if incident.get('attempts', 0) and now - incident.get('last_attempt', 0) < retry_seconds:
        return bool(delivered)
    incident.update(last_attempt=now, attempts=incident.get('attempts', 0) + 1)
    if config is None:
        incident['delivery_error_type'] = 'DestinationNotConfigured'
        return False
    try:
        receipt = send(config, render(incident), now)
    except Exception as error:
        # Never log webhook URLs, headers, secrets, response bodies or raw exceptions.
        incident['delivery_error_type'] = type(error).__name__
        return False
    incident.update(delivered_at=now)
    if isinstance(receipt, dict) and receipt.get('message_id'):
        incident['delivery_receipt'] = {key: receipt[key] for key in ('provider', 'message_id', 'chat_id') if key in receipt}
    incident.pop('delivery_error_type', None)
    return True


def main():
    import fcntl
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('mode', choices=['failure', 'watch'])
    parser.add_argument('--unit', default='knowhub-retention.service')
    parser.add_argument('--config', default='/etc/knowhub/retention-alert.json')
    parser.add_argument('--state-dir', default='/var/lib/knowhub-retention-alert')
    parser.add_argument('--retention-state', default='/var/lib/knowhub-retention')
    args = parser.parse_args()
    os.umask(0o077)
    root = Path(args.state_dir)
    root.mkdir(parents=True, exist_ok=True, mode=0o700)
    with (root / 'execution.lock').open('a+') as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        now = time.time()
        state = read(root / 'state.json', {})
        config = settings(args.config)
        if args.mode == 'failure':
            status = unit_status(args.unit)
            if args.unit.endswith('-probe.service'):
                event = {'key': 'probe:' + (status.get('InvocationID') or str(int(now))), 'kind': 'probe'}
            else:
                event = detect(status, True, latest_applied(args.retention_state), now)
        else:
            status = unit_status('knowhub-retention.service')
            enabled = subprocess.run(['systemctl', 'is-enabled', '--quiet', 'knowhub-retention.timer'], timeout=15).returncode == 0
            event = detect(status, enabled, latest_applied(args.retention_state), now)
        reconcile(state, event, now)
        atomic(root / 'state.json', state)
        ok = attempt(state, config, now)
        atomic(root / 'state.json', state)
        health = {'checked_at': now, 'transport_configured': config is not None, 'incident_kind': state.get('incident', {}).get('kind'), 'notification_delivered': bool(state.get('incident', {}).get('delivered_at')), 'delivery_ok': ok}
        atomic(root / 'health.json', health)
        print(json.dumps(health))
        return 0 if ok else 1


if __name__ == '__main__':
    try:
        sys.exit(main())
    except Exception as error:
        print(json.dumps({'alert_handler_failed': True, 'error_type': type(error).__name__}))
        sys.exit(1)
