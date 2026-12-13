#!/usr/bin/env python3
# coding: utf-8
"""Notify disk pressure using the installed monitor's exact thresholds and sender."""
import argparse
import datetime as dt
import importlib.util
import json
import os
from pathlib import Path
import sys
import time


def load_module(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


sender = load_module('retention_alert', Path(__file__).with_name('knowhub_retention_alert.py'))
GIB = 1024 ** 3


def validate(samples):
    if set(samples) != {'root', 'sata'}:
        raise ValueError('expected_two_disk_samples')
    for name, value in samples.items():
        expected = '/' if name == 'root' else '/mnt/sata0'
        if value.get('path') != expected:
            raise ValueError('unexpected_disk_path')
        if any(type(value.get(key)) is not int for key in ['available_bytes', 'warning_bytes', 'release_floor_bytes']):
            raise ValueError('invalid_capacity_sample')
        if not 0 <= value['available_bytes'] or not 0 < value['release_floor_bytes'] <= value['warning_bytes']:
            raise ValueError('invalid_capacity_thresholds')


def update_disk(bucket, name, sample, now, recovery_margin=GIB):
    """Escalate immediately; recover only one GiB above the existing warning line."""
    free, warning, floor = (sample[k] for k in ['available_bytes', 'warning_bytes', 'release_floor_bytes'])
    level = 'critical' if free < floor else 'warning' if free < warning else 'normal'
    old = bucket.get('incident')
    low = old and old['kind'] == 'disk_low'
    if level != 'normal':
        if not low:
            bucket['incident'] = {'key': 'disk:' + name + ':' + str(now), 'kind': 'disk_low', 'disk': name, 'detected_at': now, 'attempts': 0, 'last_attempt': 0, 'delivered_at': 0, 'peak_level': level}
        elif level == 'critical' and old['peak_level'] != 'critical':
            old.update(key=old['key'] + ':critical', detected_at=now, attempts=0, last_attempt=0, delivered_at=0, peak_level='critical')
            old.pop('delivery_receipt', None)
        bucket['incident'].update(level=level, sample=sample, sample_at=now)
    elif low:
        old.update(level='recovering', sample=sample, sample_at=now)
        if free >= warning + recovery_margin:
            bucket['incident'] = {'key': 'recovered:' + old['key'], 'kind': 'recovered', 'disk': name, 'detected_at': now, 'attempts': 0, 'last_attempt': 0, 'delivered_at': 0, 'previous_failure_delivered': bool(old.get('delivered_at')), 'sample': sample, 'sample_at': now}
    bucket.update(last_sample=sample, last_sample_at=now)
    return bucket


def render(incident):
    stamp = dt.datetime.fromtimestamp(incident['detected_at'], dt.timezone(dt.timedelta(hours=8))).isoformat()
    kind = incident['kind']
    if kind == 'probe':
        text = '[KnowHub 磁盘告警演练] 通知链路测试，不代表实际磁盘不足；未占满磁盘、删除文件或重启应用。'
        for name, sample in incident['samples'].items():
            text += '\n' + sample['path'] + ' 当前可用 %.2f GiB；预警 <%.0f GiB；紧急 <%.0f GiB。' % tuple(sample[k] / GIB for k in ['available_bytes', 'warning_bytes', 'release_floor_bytes'])
    elif 'disk' in incident:
        sample = incident['sample']
        title = '磁盘空间已恢复' if kind == 'recovered' else '磁盘空间紧急告警' if incident['level'] == 'critical' else '磁盘空间不足告警（恢复观察中）' if incident['level'] == 'recovering' else '磁盘空间不足告警'
        text = '[KnowHub 告警] ' + title + '\n磁盘：' + sample['path']
        text += '\n可用 %.2f GiB；预警线 %.0f GiB；紧急线 %.0f GiB；恢复线 %.0f GiB。' % tuple(x / GIB for x in [sample['available_bytes'], sample['warning_bytes'], sample['release_floor_bytes'], sample['warning_bytes'] + GIB])
        if kind == 'recovered' and not incident.get('previous_failure_delivered'):
            text += '\n此前磁盘告警未送达，当前容量已恢复。'
    else:
        text = '[KnowHub 告警] ' + ('磁盘空间检查已恢复' if kind == 'recovered' else '磁盘空间检查异常，无法确认容量')
    return text + '\n事件时间：' + stamp + '\n定位：journalctl -u knowhub-capacity-alert.service --since today\n状态：/var/lib/knowhub-capacity-alert/health.json'


def process(state, samples, config, now, send=sender.deliver, error_type=None, persist=lambda state: None):
    buckets = state.setdefault('disks', {})
    monitor = state.setdefault('monitor', {})
    if samples is not None:
        validate(samples)
        for name, sample in samples.items():
            update_disk(buckets.setdefault(name, {}), name, sample, now)
        sender.reconcile(monitor, None, now)
    else:
        current = monitor.get('incident')
        key = current['key'] if current and current['kind'] == 'failed' else 'capacity-monitor:' + str(now)
        sender.reconcile(monitor, {'key': key, 'kind': 'failed', 'error_type': error_type}, now)
    # Persist the pending incidents before any network call.
    state['last_checked_at'] = now
    persist(state)
    ok = True
    for bucket in [*buckets.values(), monitor]:
        result = sender.attempt(bucket, config, now, send=send, render=render)
        ok = result and ok
        persist(state)
    return {'checked_at': now, 'transport_configured': config is not None, 'measurement_ok': samples is not None, 'delivery_ok': ok, 'disks': {name: {'last_sample': bucket.get('last_sample'), 'incident_kind': bucket.get('incident', {}).get('kind'), 'incident_level': bucket.get('incident', {}).get('level'), 'delivered_at': bucket.get('incident', {}).get('delivered_at', 0)} for name, bucket in buckets.items()}, 'monitor_incident': monitor.get('incident', {}).get('kind')}


def main():
    import fcntl
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('mode', choices=['watch', 'probe'])
    parser.add_argument('--config', default='/etc/knowhub/retention-alert.json')
    parser.add_argument('--monitor-source', default='/opt/knowhub-capacity/capacity_monitor.py')
    parser.add_argument('--state-dir')
    args = parser.parse_args()
    os.umask(0o077)
    root = Path(args.state_dir or ('/var/lib/knowhub-capacity-alert' if args.mode == 'watch' else '/var/lib/knowhub-capacity-alert-probe'))
    root.mkdir(mode=0o700, parents=True, exist_ok=True)
    with (root / 'execution.lock').open('a+') as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        config = sender.settings(args.config)
        state = sender.read(root / 'state.json', {})
        now = time.time()
        samples, error_type = None, None
        try:
            monitor = load_module('capacity_monitor', args.monitor_source)
            samples = monitor.disks()
            validate(samples)
        except Exception as error:
            samples, error_type = None, type(error).__name__
        persist = lambda value: sender.atomic(root / 'state.json', value)
        if args.mode == 'probe':
            if samples is None:
                raise RuntimeError('probe_requires_real_disk_measurements')
            if not state.get('incident'):
                state['incident'] = {'key': 'disk-probe:' + str(now), 'kind': 'probe', 'detected_at': now, 'attempts': 0, 'last_attempt': 0, 'delivered_at': 0, 'samples': samples}
            persist(state)
            ok = sender.attempt(state, config, now, render=render)
            persist(state)
            health = {'checked_at': now, 'probe': True, 'transport_configured': config is not None, 'delivery_ok': ok, 'notification_delivered': bool(state['incident'].get('delivered_at'))}
        else:
            health = process(state, samples, config, now, error_type=error_type, persist=persist)
        sender.atomic(root / 'health.json', health)
        print(json.dumps(health))
        return 0 if health['delivery_ok'] else 1


if __name__ == '__main__':
    try:
        sys.exit(main())
    except Exception as error:
        print(json.dumps({'capacity_alert_failed': True, 'error_type': type(error).__name__}))
        sys.exit(1)
