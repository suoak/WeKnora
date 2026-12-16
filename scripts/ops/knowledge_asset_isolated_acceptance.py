"""Read-only isolation inventory and independent phase validation; NEVER executes a cutover.

All remote SQL is read-only. No Docker control, host file creation, Redis write,
authentication refresh or provider request is available through this helper.
Private manifests use the existing CurrentUser-DPAPI adapter, separately from
the shared acceptance state. See FEISHU_ISOLATION_EXECUTION.md before use.
"""

import argparse
import ast
import datetime
import hashlib
import inspect
import json
from pathlib import Path
import re
import subprocess
import uuid


PG = 'knowhub-feishu-v2-d6e99d894d3a-postgres-1'
REDIS = 'knowhub-feishu-single-redis-20261211'
OLD_DB = 'feishu_reliability_main_retry1_20261211'
TENANT = 10031
SETTING_KEYS = ['integration.feishu.personal_app'] + [
    'model.default.' + role + '_id' for role in ['chat', 'summary', 'embedding', 'rerank', 'vlm', 'asr']
]
TENANT_COLUMNS = ('id,name,description,status,retriever_engines,business,storage_quota,'
                  'default_settings,created_at,deleted_at')
USER_COLUMNS = ('id,username,email,password_hash,tenant_id,is_active,can_access_all_tenants,'
                'is_system_admin,created_at,updated_at,deleted_at')
SETTING_COLUMNS = ('key,value,value_type,category,description,is_secret,requires_restart,'
                   'last_modified_by,created_at,updated_at')
MODEL_COLUMNS = ('id,tenant_id,name,display_name,type,source,description,parameters,is_default,'
                 'is_builtin,managed_by,status,deleted_at')
EMPTY_TABLES = ['knowledge_bases', 'knowledges', 'chunks', 'resources', 'resource_bindings',
                'data_sources', 'sync_logs', 'task_pending_ops',
                'feishu_connections', 'feishu_oauth_states', 'feishu_personal_imports',
                'feishu_personal_attempts', 'feishu_legacy_resources', 'tenant_api_keys',
                'feishu_personal_resources', 'feishu_personal_grant_epochs', 'feishu_legacy_attempts',
                'vector_stores', 'task_dead_letters', 'knowledge_asset_lifecycles', 'knowledge_asset_wiki_holds']
PHASES = ['inspect', 'validate-prepare', 'validate-cutover', 'verify']
SEED_ROWS = {
    'model_catalog_configs': {'id': 1, 'version': 0, 'overlay': {'providers': {}}, 'history': [], 'updated_by': ''},
    'source_id_link_policy_state': {'id': 1, 'enabled': True},
    'evaluation_run_admission': {'id': 1, 'revision': 0},
}
ENDPOINT_KEYS = ['REDIS_ADDR', 'REDIS_URL', 'REDIS_DB', 'DB_HOST', 'DB_PORT', 'DB_NAME',
                 'PGHOST', 'PGPORT', 'PGDATABASE', 'DATABASE_URL', 'POSTGRES_DSN', 'PGVECTOR_DSN', 'DB_DSN', 'PG_DSN']
READINESS_ORIGIN = 'http://172.30.232.42:8080'


class Blocked(Exception):
    """A safe public error code; never contains server stderr or raw records."""


def digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, separators=(',', ':'),
                                     ensure_ascii=False).encode()).hexdigest()


def parse_timestamp(value):
    """Python 3.9-compatible, timezone-aware parsing for every serving timestamp."""
    import datetime

    if not isinstance(value, str):
        raise ValueError('INVALID_TIMESTAMP')
    stamp = datetime.datetime.fromisoformat(value[:-1] + '+00:00' if value.endswith('Z') else value)
    if stamp.tzinfo is None or stamp.utcoffset() is None:
        raise ValueError('TIMESTAMP_ZONE_REQUIRED')
    return stamp


def published_bindings(service, default_port):
    """Only Docker's resolved bindings attest a published port; requests may be ephemeral."""
    import ipaddress

    ports = service.get('NetworkSettings', {}).get('Ports')
    if not isinstance(ports, dict):
        raise Blocked('PUBLISHED_PORT_METADATA_UNAVAILABLE')
    key = str(default_port) + '/tcp'
    bindings = ports.get(key)
    requested = (service.get('HostConfig', {}).get('PortBindings') or {}).get(key)
    if requested and not bindings:
        raise Blocked('PUBLISHED_PORT_METADATA_UNAVAILABLE')
    if bindings is None:
        return []
    if not isinstance(bindings, list):
        raise Blocked('PUBLISHED_PORT_METADATA_INVALID')
    resolved = []
    for binding in bindings:
        try:
            raw_address = binding['HostIp']
            if not isinstance(raw_address, str):
                raise ValueError('invalid address')
            address = ipaddress.ip_address(raw_address)
            raw_port = binding['HostPort']
            if not isinstance(raw_port, str) or not raw_port.isascii() or not raw_port.isdecimal():
                raise ValueError('invalid port')
            port = int(raw_port)
            if not 1 <= port <= 65535:
                raise ValueError('invalid port')
        except (KeyError, TypeError, ValueError):
            raise Blocked('PUBLISHED_PORT_METADATA_INVALID') from None
        item = (address, port)
        if item in resolved:
            raise Blocked('PUBLISHED_PORT_METADATA_AMBIGUOUS')
        resolved.append(item)
    return resolved


def service_endpoint(host, port, service, peer, default_port):
    """Resolve Docker aliases only on shared networks, and IP/published endpoints explicitly."""
    import ipaddress

    def normalized(value):
        try:
            address = ipaddress.ip_address(value)
            return str(getattr(address, 'ipv4_mapped', None) or address)
        except ValueError:
            return value.lower().rstrip('.')
    bindings = published_bindings(service, default_port)
    host = normalized(host)
    mapped = []
    for entry in peer.get('HostConfig', {}).get('ExtraHosts') or []:
        alias, separator, address = entry.partition(':')
        if separator and alias.lower().rstrip('.') == host:
            mapped.append(normalized(address.strip('[]')))
    for name, network in service['NetworkSettings']['Networks'].items():
        addresses = [normalized(network.get(key) or '') for key in ['IPAddress', 'GlobalIPv6Address']]
        if (host in addresses or set(mapped) & set(addresses)) and port == default_port:
            return True
        shared = any(item['NetworkID'] == network['NetworkID']
                     for item in (peer['NetworkSettings']['Networks'] or {}).values())
        aliases = {service['Name'].lstrip('/').lower().rstrip('.'),
                   *(v.lower().rstrip('.') for v in network.get('Aliases') or [])}
        if shared and host != 'localhost' and host in aliases and port == default_port:
            return True
    hosts = {host, *mapped}
    if 'host-gateway' in hosts:
        hosts.add('172.30.232.42')
    # No DNS/network request: localhost conservatively represents both standard
    # loopbacks. Each candidate must still match its own published IP family.
    if 'localhost' in hosts:
        hosts.update(['127.0.0.1', '::1'])
    host_network = peer.get('HostConfig', {}).get('NetworkMode') == 'host'
    for value in hosts:
        try:
            address = ipaddress.ip_address(value)
            address = getattr(address, 'ipv4_mapped', None) or address
        except ValueError:
            continue
        if address.is_loopback and not host_network:
            continue
        for bound, published_port in bindings:
            if port != published_port or address.version != bound.version:
                continue
            if address == bound or bound.is_unspecified and (
                    address == ipaddress.ip_address('172.30.232.42') or host_network and address.is_loopback):
                return True
    return False


def classify_consumers(records, pg, redis, old_db, new_db, old_redis_db):
    """Narrow selector inventory, no name heuristics, credentials or task payload output."""
    import shlex
    import urllib.parse

    def endpoint(raw, default_port, url=False, schemes=()):
        parsed = urllib.parse.urlsplit(raw if url else '//' + raw)
        if url and parsed.scheme not in schemes or not parsed.hostname or parsed.fragment:
            raise ValueError('MALFORMED_ENDPOINT_SELECTOR')
        port = parsed.port if parsed.port is not None else default_port
        host = urllib.parse.unquote(parsed.hostname).lower().rstrip('.')
        if any(c.isspace() or c in ',/%@' for c in host):
            raise ValueError('AMBIGUOUS_OR_MALFORMED_ENDPOINT')
        if not 1 <= port <= 65535 or not url and (parsed.path or parsed.query or parsed.username):
            raise ValueError('MALFORMED_ENDPOINT_SELECTOR')
        return parsed, host, port

    result = []
    for record in records:
        values = {}
        for entry in record['Config'].get('Env') or []:
            if entry is None:
                continue
            key, value = entry.split('=', 1)
            if key in values:
                raise ValueError('DUPLICATE_ENDPOINT_SELECTOR')
            values[key] = value
        redis_options, db_options = [], []
        non_postgres_url = False
        for key in ['REDIS_ADDR', 'REDIS_URL']:
            if not values.get(key):
                continue
            parsed, host, port = endpoint(values[key], 6379, key == 'REDIS_URL', ('redis', 'rediss'))
            db = values.get('REDIS_DB') or '0'
            if key == 'REDIS_URL':
                path = urllib.parse.unquote(parsed.path.lstrip('/'))
                query = urllib.parse.parse_qs(parsed.query, keep_blank_values=True)
                if 'db' in query and len(query['db']) != 1:
                    raise ValueError('AMBIGUOUS_REDIS_DATABASE')
                db = query.get('db', [path or '0'])[0]
                if path and 'db' in query and path != db or values.get('REDIS_DB') and values['REDIS_DB'] != db:
                    raise ValueError('AMBIGUOUS_REDIS_DATABASE')
            if not db.isdecimal() or int(db) > 2147483647:
                raise ValueError('MALFORMED_REDIS_DATABASE')
            same = service_endpoint(host, port, redis, record, 6379)
            redis_options.append(('same' if same else (host, port), int(db)))
        for host_key, port_key, db_key in [('DB_HOST', 'DB_PORT', 'DB_NAME'), ('PGHOST', 'PGPORT', 'PGDATABASE')]:
            if values.get(host_key):
                address = values[host_key]
                if ':' in address and not address.startswith('['):
                    address = '[' + address + ']'
                _, host, port = endpoint(address + ':' + (values.get(port_key) or '5432'), 5432)
                db_options.append((host, port, values.get(db_key) or ''))
        for key in ['DATABASE_URL', 'POSTGRES_DSN', 'PGVECTOR_DSN', 'DB_DSN', 'PG_DSN']:
            if not values.get(key):
                continue
            raw = values[key]
            if '://' in raw:
                scheme = urllib.parse.urlsplit(raw).scheme
                if key in ['DATABASE_URL', 'DB_DSN'] and scheme in [
                        'mysql', 'mariadb', 'sqlite', 'sqlite3', 'mongodb', 'mongodb+srv', 'mssql', 'sqlserver']:
                    non_postgres_url = True
                    continue  # a generic selector for another engine is not a PG consumer
                parsed, host, port = endpoint(raw, 5432, True, ('postgres', 'postgresql'))
                query = urllib.parse.parse_qs(parsed.query)
                if any(k in query for k in ['host', 'port', 'dbname', 'database']):
                    raise ValueError('AMBIGUOUS_POSTGRES_SELECTOR')
                db = urllib.parse.unquote(parsed.path.lstrip('/'))
            else:
                fields = [entry.split('=', 1) for entry in shlex.split(raw)]
                if any(len(entry) != 2 for entry in fields) or len(dict(fields)) != len(fields):
                    raise ValueError('MALFORMED_POSTGRES_SELECTOR')
                fields = dict(fields)
                _, host, port = endpoint(fields.get('host', '') + ':' + fields.get('port', '5432'), 5432)
                db = fields.get('dbname', '')
            db_options.append((host, port, db))
        normalized = [('same' if service_endpoint(h, n, pg, record, 5432) else (h, n), db)
                      for h, n, db in db_options]
        if values.get('REDIS_DB') and not redis_options or not db_options and (
                values.get('PGDATABASE') or values.get('DB_NAME') and not non_postgres_url):
            raise ValueError('DATABASE_WITHOUT_ENDPOINT_SELECTOR')
        if len(set(redis_options)) > 1 or len(set(normalized)) > 1:
            raise ValueError('AMBIGUOUS_COMPETING_CONFIGURATION')
        if any(not db for identity, db in normalized if identity == 'same'):
            raise ValueError('UNKNOWN_COMPETING_DATABASE')
        redis_db = next((db for identity, db in redis_options if identity == 'same'), None)
        databases = sorted({db for identity, db in normalized if identity == 'same'})
        result.append({'id': record['Id'], 'name': record['Name'].lstrip('/'), 'running': record['State']['Running'],
                       'redis_db': redis_db, 'databases': databases,
                       'namespace_app': bool(set(databases) & {old_db, new_db} or
                                             redis_db is not None and redis_db == old_redis_db)})
    return result


def consumer_state(consumers, phase, target, target_name, number):
    """Only the exact fully pinned target APP may consume its new namespace at verify."""
    excluded = target.get('Id') if phase == 'verify' and target.get('Name', '').lstrip('/') == target_name else None
    others = [row for row in consumers if not (row['id'] == excluded and row['name'] == target_name)]
    configured = {row['redis_db'] for row in others if row['redis_db'] is not None}
    running = sorted(row['id'] for row in others if row['running'] and (
        row['namespace_app'] or number is not None and row['redis_db'] == number))
    return configured, running


def validate_seeds(new, earliest):
    for table, expected in SEED_ROWS.items():
        rows = new['migration_seeds'][table]
        if len(rows) != 1 or new['all_table_counts'].get(table) != 1:
            raise Blocked('MIGRATION_SEED_SINGLETON_MISMATCH')
        row = dict(rows[0])
        if table == 'model_catalog_configs':
            stamp = row.pop('updated_at', None)
            try:
                if not stamp or not parse_timestamp(earliest) <= parse_timestamp(stamp) <= parse_timestamp(new['server_now']):
                    raise ValueError('timestamp outside preparation')
            except (TypeError, ValueError):
                raise Blocked('MIGRATION_SEED_TIMESTAMP_NOT_FRESH') from None
        if digest(row) != digest(expected):
            raise Blocked('MIGRATION_SEED_SEMANTIC_MISMATCH')
    rollout = new['fresh_rollout']
    if len(rollout) != 1:
        raise Blocked('FRESH_ROLLOUT_SINGLETON_REQUIRED')
    row = dict(rollout[0])
    try:
        stamps = [parse_timestamp(row.pop(key))
                  for key in ['value', 'created_at', 'updated_at']]
        if len(set(stamps)) != 1 or not parse_timestamp(earliest) <= stamps[0] <= parse_timestamp(new['server_now']):
            raise Blocked('FRESH_ROLLOUT_TIMESTAMP_MISMATCH')
    except (KeyError, ValueError, TypeError, AttributeError):
        raise Blocked('FRESH_ROLLOUT_TIMESTAMP_MISMATCH') from None
    if row != {'key': 'usage.analytics.mcp_server_collecting_since', 'value_type': 'string', 'category': 'internal',
               'description': 'Go MCP server collection rollout epoch', 'is_secret': False,
               'requires_restart': False, 'last_modified_by': ''}:
        raise Blocked('FRESH_ROLLOUT_SEMANTIC_MISMATCH')


def target_ready(record):
    declared = (record.get('Config', {}).get('Healthcheck') or {}).get('Test')
    health = record.get('State', {}).get('Health')
    if not record['State']['Running'] or (health is not None or declared and declared[0] != 'NONE') and (
            not health or health.get('Status') != 'healthy'):
        raise Blocked('TARGET_CONTAINER_NOT_READY')


def validate_file_policy(live, phase):
    if not live['new_db_exists'] or set(live['file_states']) != {'files', 'feishu-staging', 'docreader'}:
        raise Blocked('FRESH_DB_AND_ALL_OWN_ROOTS_REQUIRED')
    if set(live['file_states'].values()) != {'empty'}:
        code = 'FILE_ROOT_NOT_EMPTY_AFTER_READINESS' if phase == 'verify' else 'FRESH_EMPTY_ROOTS_REQUIRED'
        raise Blocked(code)


def empty_root_state(path, owner_uid):
    """Read at most one entry; never inspect a child, open its bytes or follow links."""
    import os
    import stat

    try:
        original = path.lstat()
    except FileNotFoundError:
        return 'absent'
    if not stat.S_ISDIR(original.st_mode) or original.st_uid != owner_uid:
        raise ValueError('UNSAFE_FILE_ROOT')
    if os.name != 'posix':  # offline Windows fixture; the remote collector is Linux-only
        with os.scandir(path) as entries:
            return 'nonempty' if next(entries, None) is not None else 'empty'
    descriptor = os.open(path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        current = os.fstat(descriptor)
        if (current.st_dev, current.st_ino, current.st_uid) != (original.st_dev, original.st_ino, owner_uid):
            raise ValueError('FILE_ROOT_CHANGED')
        with os.scandir(descriptor) as entries:
            return 'nonempty' if next(entries, None) is not None else 'empty'
    finally:
        os.close(descriptor)


def collect_inventory(run, template, monotonic=None):
    """Full actual-ID scan, bounded by count, bytes, batch size and elapsed time."""
    import json
    import re
    import subprocess
    import time

    clock = monotonic or time.monotonic
    started = clock()
    total_bytes = 0

    def read(argv, byte_limit):
        nonlocal total_bytes
        remaining = 60 - (clock() - started)
        if remaining <= 0:
            raise Blocked('INVENTORY_RUNTIME_LIMIT')
        try:
            data = run(argv, timeout=min(15, remaining))
        except subprocess.TimeoutExpired:
            raise Blocked('INVENTORY_RUNTIME_LIMIT') from None
        if clock() - started >= 60:
            raise Blocked('INVENTORY_RUNTIME_LIMIT')
        total_bytes += len(data)
        if len(data) > byte_limit or total_bytes > 8 * 1024**2:
            raise Blocked('INVENTORY_BYTE_LIMIT')
        return data

    raw = read(['docker', 'ps', '-a', '-q', '--no-trunc'], 1024 * 65)
    try:
        identities = raw.decode('ascii').splitlines()
    except UnicodeDecodeError:
        raise Blocked('INVENTORY_IDS_INVALID') from None
    if not 1 <= len(identities) <= 1024 or len(set(identities)) != len(identities) or any(
            not re.fullmatch('[0-9a-f]{64}', identity) for identity in identities):
        raise Blocked('INVENTORY_IDS_INVALID')
    inventory, seen, projected_bytes, batches = [], set(), 0, 0
    for offset in range(0, len(identities), 64):
        requested = identities[offset:offset + 64]
        data = read(['docker', 'inspect', '--format', template, *requested], 1024**2)
        projected_bytes += len(data)
        batches += 1
        try:
            records = [json.loads(line) for line in data.decode('utf8').splitlines()]
            returned = [row['Id'] for row in records]
        except (UnicodeDecodeError, ValueError, TypeError, KeyError):
            raise Blocked('INVENTORY_PROJECTION_INVALID') from None
        if any(not isinstance(identity, str) or not re.fullmatch('[0-9a-f]{64}', identity) for identity in returned):
            raise Blocked('INVENTORY_PROJECTION_ID_MISMATCH')
        if len(returned) != len(requested) or len(set(returned)) != len(returned) or \
                set(returned) != set(requested) or seen.intersection(returned):
            raise Blocked('INVENTORY_PROJECTION_ID_MISMATCH')
        seen.update(returned)
        inventory.extend(records)
    if seen != set(identities):
        raise Blocked('INVENTORY_PROJECTION_ID_MISMATCH')
    elapsed = clock() - started
    if elapsed >= 60:
        raise Blocked('INVENTORY_RUNTIME_LIMIT')
    return inventory, {'count': len(inventory), 'id_bytes': len(raw), 'projection_bytes': projected_bytes,
                       'batches': batches, 'duration_seconds': elapsed}


def remote_probe():
    """Self-contained remote collector. PARAMS is supplied over the established SSH transport."""
    import datetime
    import hashlib
    import json
    import io
    import os
    import pathlib
    import re
    import socket
    import subprocess
    import tarfile

    p = PARAMS  # noqa: F821 -- injected before this function's source
    assert socket.gethostname() == 'aqyfzx10' and os.geteuid() == 1000

    def run(argv, data=None, timeout=40):
        result = subprocess.run(argv, input=data, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=timeout)
        if result.returncode:
            raise RuntimeError('READ_ONLY_PROBE_COMMAND_FAILED')
        if len(result.stdout) > 8 * 1024**2:
            raise RuntimeError('BOUNDED_METADATA_LIMIT')
        return result.stdout

    def docker(name):
        return json.loads(run(['docker', 'inspect', name]))[0]

    def env(record):
        return dict(item.split('=', 1) for item in record['Config']['Env'] if '=' in item)

    def sql(db, query):
        assert re.fullmatch(r'[a-z][a-z0-9_]{0,62}', db)
        statement = "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY; SET LOCAL statement_timeout='8s';\n"
        statement += query + ';\nCOMMIT;'
        return json.loads(run(['docker', 'exec', '-i', p['pg'], 'sh', '-c',
                               'exec psql -X -qAt -U "$POSTGRES_USER" -d "$1" -v ON_ERROR_STOP=1',
                               'isolation-read', db], statement.encode()))

    def rows(table, predicate, columns='*'):
        assert re.fullmatch(r'[a-z_]+', table)
        return "COALESCE((SELECT jsonb_agg(to_jsonb(r) ORDER BY to_jsonb(r)::text) FROM (SELECT " + \
            columns + ' FROM ' + table + ' WHERE ' + predicate + ") r),'[]'::jsonb)"

    components = {}
    for component in ['app', 'frontend', 'docreader']:
        record = docker('knowhub-asset-p0-' + component + '-' + p['old_sha'][:12])
        assert record['Config']['Labels']['knowhub.asset-application'] == p['old_sha']
        components[component] = record
    app = components['app']
    values = env(app)
    assert values['DB_NAME'] == p['old_db']
    assert values.get('DB_DRIVER', '') in ['', 'postgres', 'postgresql']
    assert values.get('FEISHU_SYNC_WORKER_ID', '') == ''
    assert values.get('FEISHU_SYNC_EXPECTED_WORKERS', '') == ''
    assert values.get('FEISHU_SYNC_SOURCE_SHA') == p['old_sha']
    assert values.get('FEISHU_SYNC_SAFETY_MODE', 'automatic') in ['', 'automatic']
    pg, redis = docker(p['pg']), docker(p['redis'])
    assert pg['State']['Running'] and redis['State']['Running']
    def endpoints(record):
        return {record['Name'].lstrip('/')} | {
            item for network in record['NetworkSettings']['Networks'].values()
            for item in [*(network.get('Aliases') or []), network.get('IPAddress', '')] if item}
    assert values['DB_HOST'] in endpoints(pg) and str(values['DB_PORT']) == '5432'
    redis_host, redis_port = values['REDIS_ADDR'].rsplit(':', 1)
    assert redis_host in endpoints(redis) and redis_port == '6379'
    parent = pathlib.Path(p['parent'])
    assert parent.resolve() == parent and parent.stat().st_uid == os.geteuid()
    if p.get('phase') != 'inspect':
        # Verify the ORIGINAL execution lease without opening it writable,
        # changing its PID receipt or pretending this reader owns the lease.
        lock = parent / '.resource-execution.lock'
        stat = lock.lstat()
        assert not lock.is_symlink() and stat.st_uid == os.geteuid()
        matching = []
        for line in pathlib.Path('/proc/locks').read_text().splitlines():
            fields = line.split()
            if len(fields) < 6 or fields[1] != 'FLOCK' or fields[3] != 'WRITE':
                continue
            major, minor, inode = fields[5].split(':')
            if (int(major, 16), int(minor, 16), int(inode)) == \
                    (os.major(stat.st_dev), os.minor(stat.st_dev), stat.st_ino):
                matching.append(int(fields[4]))
        assert matching == [p['lease_pid']] and (pathlib.Path('/proc') / str(p['lease_pid'])).stat().st_uid == 1000
    run_root = parent / ('asset-acceptance-' + p['run_id'])
    assert run_root.resolve() == run_root and not run_root.is_symlink()
    if run_root.exists():
        assert run_root.stat().st_uid == os.geteuid()
    file_roots, file_states = {}, {}
    for leaf in ['files', 'feishu-staging', 'docreader']:
        path = run_root / leaf
        assert parent in path.parents and path.resolve() == path and not path.is_symlink()
        state = empty_root_state(path, os.geteuid())
        file_roots[leaf], file_states[leaf] = str(path), state
    base = pathlib.PurePosixPath(values.get('LOCAL_STORAGE_BASE_DIR', ''))
    assert base.is_absolute() and values.get('STORAGE_TYPE', 'local') == 'local'
    file_mounts = [m for m in app['Mounts'] if base == pathlib.PurePosixPath(m['Destination'])]
    assert len(file_mounts) == 1 and file_mounts[0]['Type'] == 'bind'
    binds, config_files = {}, {}
    for component, record in components.items():
        binds[component] = {}
        for mount in record['Mounts']:
            destination = mount['Destination']
            leaf = {'/data/files': 'files', '/data/feishu-staging': 'feishu-staging',
                    '/tmp/docreader': 'docreader'}.get(destination)
            if leaf:
                assert mount['Type'] == 'bind' and pathlib.Path(mount['Source']).resolve() == pathlib.Path(mount['Source'])
                binds[component][destination] = {'old': mount['Source'], 'new': file_roots[leaf]}
            elif destination in ['/app/config/config.yaml', '/app/config/builtin_models.yaml']:
                source = pathlib.Path(mount['Source'])
                assert source.is_file() and not source.is_symlink() and source.resolve() == source
                config_files[destination] = hashlib.sha256(source.read_bytes()).hexdigest()
            else:
                # Unknown mounts cannot silently retain another source/cache path.
                raise RuntimeError('UNREVIEWED_MOUNT_DESTINATION')
    assert set(binds['app']) == {'/data/files', '/data/feishu-staging', '/tmp/docreader'}
    assert set(binds['docreader']) == {'/tmp/docreader'} and not binds['frontend']
    assert binds['app']['/tmp/docreader']['new'] == binds['docreader']['/tmp/docreader']['new']
    assert set(config_files) == {'/app/config/config.yaml', '/app/config/builtin_models.yaml'}

    def redis_read(command, number=0):
        assert command in ['DBSIZE', 'CLIENT LIST']
        auth = ''
        if values.get('REDIS_PASSWORD'):
            username = json.dumps(values['REDIS_USERNAME']) + ' ' if values.get('REDIS_USERNAME') else ''
            auth = 'AUTH ' + username + json.dumps(values['REDIS_PASSWORD']) + '\n'
        text = run(['docker', 'exec', '-i', p['redis'], 'redis-cli', '--raw'],
                   (auth + 'SELECT ' + str(number) + '\n' + command + '\n').encode()).decode()
        assert not any(word in text for word in ['NOAUTH', 'WRONGPASS', 'ERR '])
        return text.strip().splitlines()

    clients = {}
    for line in redis_read('CLIENT LIST'):
        if ' db=' in line:
            number = int(dict(part.split('=', 1) for part in line.split() if '=' in part)['db'])
            clients[str(number)] = clients.get(str(number), 0) + 1
    # Only endpoint selectors are returned for other existing containers, not
    # their complete ENV. Never inspect a guessed historical container name.
    tests = ' '.join('(eq (index (split . "=") 0) "' + key + '")' for key in p['endpoint_keys'])
    template = ('{"Id":{{json .Id}},"Name":{{json .Name}},"State":{"Running":{{json .State.Running}}},'
                '"HostConfig":{"ExtraHosts":{{json .HostConfig.ExtraHosts}},"NetworkMode":{{json .HostConfig.NetworkMode}}},'
                '"NetworkSettings":{"Networks":{{json .NetworkSettings.Networks}}},"Config":{"Env":['
                '{{range .Config.Env}}{{if or ' + tests + '}}{{json .}},{{end}}{{end}}null]}}')
    inventory, inventory_bounds = collect_inventory(run, template)
    consumers = classify_consumers(inventory, pg, redis, p['old_db'], p['new_db'], int(values.get('REDIS_DB') or '0'))
    configured, running = consumer_state(consumers, 'inspect', {}, '', p.get('new_redis_db'))
    sizes = {str(number): int(redis_read('DBSIZE', number)[-1]) for number in range(16)}
    candidates = [number for number in range(1, 15) if sizes[str(number)] == 0 and
                  number not in configured and str(number) not in clients]
    number = p.get('new_redis_db')
    if number is None:
        number = candidates[0] if candidates else None

    uid = p['user_id']
    token_predicate = "user_id='" + uid + "' AND md5(token)='" + p['token_md5'] + "'"
    selectors = {
        'tenants': ('id=10031', p['tenant_columns']),
        'users': ("id='" + uid + "'", p['user_columns']),
        'tenant_members': ("tenant_id=10031 AND user_id='" + uid + "' AND deleted_at IS NULL", '*'),
        'auth_tokens': (token_predicate, '*'),
        'models': ("deleted_at IS NULL AND status='active' AND (tenant_id=10031 OR "
                   "(tenant_id=10000 AND is_builtin))", p['model_columns']),
        'system_settings': ("key IN (" + ','.join("'" + key + "'" for key in p['settings']) + ')', p['setting_columns']),
        'source_id_sessions': ('id IN (SELECT session_id FROM auth_tokens WHERE ' + token_predicate + ')', '*'),
        'source_id_local_sessions': ('id IN (SELECT session_id FROM auth_tokens WHERE ' + token_predicate + ')', '*'),
        'external_identities': ("user_id='" + uid + "' AND issuer IN (SELECT issuer FROM source_id_sessions "
                                'WHERE id IN (SELECT session_id FROM auth_tokens WHERE ' + token_predicate + '))', '*'),
    }
    metadata = "jsonb_build_object('version',(SELECT to_jsonb(s) FROM schema_migrations s)," + \
        "'columns',(SELECT jsonb_agg(jsonb_build_array(table_name,column_name,data_type,udt_name," + \
        "is_nullable,column_default) ORDER BY table_name,ordinal_position) FROM information_schema.columns " + \
        "WHERE table_schema='public'),'constraints',(SELECT jsonb_agg(jsonb_build_array(c.relname," + \
        "x.conname,pg_get_constraintdef(x.oid)) ORDER BY c.relname,x.conname) FROM pg_constraint x " + \
        "JOIN pg_class c ON c.oid=x.conrelid JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public')," + \
        "'indexes',(SELECT jsonb_agg(jsonb_build_array(tablename,indexname,indexdef) ORDER BY tablename,indexname) " + \
        "FROM pg_indexes WHERE schemaname='public'),'triggers',(SELECT jsonb_agg(jsonb_build_array(c.relname," + \
        "t.tgname,t.tgenabled,pg_get_triggerdef(t.oid)) ORDER BY c.relname,t.tgname) FROM pg_trigger t " + \
        "JOIN pg_class c ON c.oid=t.tgrelid JOIN pg_namespace n ON n.oid=c.relnamespace " + \
        "WHERE n.nspname='public' AND NOT t.tgisinternal),'functions',(SELECT jsonb_agg(pg_get_functiondef(f.oid) " + \
        "ORDER BY f.proname,pg_get_function_identity_arguments(f.oid)) FROM pg_proc f JOIN pg_namespace n " + \
        "ON n.oid=f.pronamespace WHERE n.nspname='public' AND f.prokind IN ('f','p')),'extensions'," + \
        "(SELECT jsonb_agg(jsonb_build_array(extname,extversion) ORDER BY extname) FROM pg_extension))"

    def database(name, count_empty=False):
        pairs = ["'schema'," + metadata]
        pairs.append("'database_info',(SELECT jsonb_build_object('name',datname,'owner',pg_get_userbyid(datdba),"
                     "'encoding',pg_encoding_to_char(encoding),'collation',datcollate,'ctype',datctype,"
                     "'acl',datacl::text,'allow_connections',datallowconn,'connection_limit',datconnlimit) "
                     "FROM pg_database WHERE datname=current_database())")
        for table, (predicate, columns) in selectors.items():
            pairs.append("'" + table + "'," + rows(table, predicate, columns))
        pairs.append("'server_now',to_jsonb(now())")
        if count_empty:
            pairs.append("'migration_seeds',jsonb_build_object(" + ','.join(
                "'" + table + "'," + rows(table, 'TRUE') for table in p['seed_tables']) + ')')
            pairs.append("'fresh_rollout'," + rows('system_settings',
                         "key='usage.analytics.mcp_server_collecting_since'", p['setting_columns']))
            pairs.append("'tenant_storage_binding',(SELECT to_jsonb(t) FROM "
                         "(SELECT id,storage_used,default_storage_backend_id FROM tenants WHERE id=10031) t)")
            tables = sql(name, "SELECT COALESCE(jsonb_agg(table_name ORDER BY table_name),'[]'::jsonb) "
                         "FROM information_schema.tables WHERE table_schema='public' AND table_type='BASE TABLE'")
            assert 1 <= len(tables) <= 512 and all(re.fullmatch(r'[a-z_][a-z0-9_]*', table) for table in tables)
            counts = ' UNION ALL '.join("SELECT '" + table + "' AS name,count(*) AS n FROM \"" + table + '\"'
                                        for table in tables)
            pairs.append("'all_table_counts',(SELECT jsonb_object_agg(name,n) FROM (" + counts + ') counted)')
            pairs.append("'fresh_storage_backends'," + rows('storage_backends', 'TRUE'))
            pairs.append("'empty_counts',jsonb_build_object(" + ','.join(
                "'" + table + "',(SELECT count(*) FROM " + table + ')' for table in p['empty_tables']) + ')')
            # Catch accidental non-whitelisted identity/config rows too.
            pairs.append("'bootstrap_counts',jsonb_build_object(" + ','.join(
                "'" + table + "',(SELECT count(*) FROM " + table + ')' for table in selectors) + ')')
            pairs.append("'extra_setting_keys',COALESCE((SELECT jsonb_agg(key ORDER BY key) FROM system_settings "
                         "WHERE key NOT IN (" + ','.join("'" + key + "'" for key in p['settings']) + ")),'[]'::jsonb)")
        return sql(name, 'SELECT jsonb_build_object(' + ','.join(pairs) + ')')

    old = database(p['old_db'])
    exists = sql('postgres', "SELECT to_jsonb(EXISTS(SELECT 1 FROM pg_database WHERE datname='" + p['new_db'] + "'))")
    new = database(p['new_db'], True) if exists else None
    stage = parent / ('asset-unified-' + p['target_sha'][:12] + p['stage_suffix'])
    staged = None
    if (stage / 'result.json').is_file() and json.loads((stage / 'result.json').read_text()).get('status') == 'PASS':
        assert stage.resolve() == stage and stage.stat().st_uid == os.geteuid()
        result = json.loads((stage / 'result.json').read_text())
        assert result['status'] == 'PASS' and result['source_sha'] == p['target_sha']
        assert set(result['images']) == {'app', 'frontend', 'docreader'}
        for item in result['images'].values():
            image = json.loads(run(['docker', 'image', 'inspect', item['id']]))[0]
            assert image['Config']['Labels']['org.opencontainers.image.revision'] == p['target_sha']
        binary = stage / 'image-app' / 'WeKnora'
        migrations = stage / 'image-app' / 'migrations' / 'versioned'
        assert binary.is_file() and migrations.is_dir()
        assert binary.resolve() == binary and migrations.resolve() == migrations
        assert all(not file.is_symlink() for file in migrations.glob('*.up.sql'))
        staged = {'images': result['images'], 'binary_sha256': hashlib.sha256(binary.read_bytes()).hexdigest(),
                  'migrations': {f.name: hashlib.sha256(f.read_bytes()).hexdigest()
                                 for f in sorted(migrations.glob('*.up.sql'))}, 'stage': str(stage)}
    installed_migrations = {}
    # docker cp to stdout is a READ, also valid after the old APP is stopped.
    archive = run(['docker', 'cp', app['Id'] + ':/app/migrations/versioned', '-'])
    with tarfile.open(fileobj=io.BytesIO(archive), mode='r|*') as source:
        for member in source:
            if member.isfile() and member.name.endswith('.up.sql'):
                installed_migrations[pathlib.PurePosixPath(member.name).name] = \
                    hashlib.sha256(source.extractfile(member).read()).hexdigest()
    migration_tools = run(['docker', 'exec', app['Id'], 'sh', '-c',
                           'for p in /app/schema-upgrade /app/migrate /usr/local/bin/migrate; '
                           'do if test -x "$p"; then printf "%s\\n" "$p"; fi; done']).decode().splitlines() \
        if app['State']['Running'] else []
    migrate = None
    if '/usr/local/bin/migrate' in migration_tools:
        tool = subprocess.run(['docker', 'exec', app['Id'], '/usr/local/bin/migrate', '-version'],
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=15)
        version = (tool.stdout + tool.stderr).decode().strip()
        assert tool.returncode == 0 and re.fullmatch(r'[vV0-9.\-+a-zA-Z ()]+', version)
        tool_hash = run(['docker', 'exec', app['Id'], 'sha256sum', '/usr/local/bin/migrate']).decode().split()[0]
        migrate = {'path': '/usr/local/bin/migrate', 'version': version, 'sha256': tool_hash}
    namespaces = {key: value for key, value in values.items() if any(
        word in key.upper() for word in ['DSN', 'DATABASE_URL', 'PGVECTOR', 'NEO4J', 'MILVUS', 'QDRANT',
                                         'ELASTIC', 'OPENSEARCH', 'VECTORSTORE', 'RETRIEVE', 'STORAGE_TYPE'])}
    guard = {'__name__': 'isolation_readonly_resource_guard'}
    exec(p['resource_guard'], guard)
    resources = guard['read_snapshot']()
    if p.get('phase') != 'inspect':
        guard['require_admission']('start', 8 * 1024**3, 10 * 1024**3)
    target_names = {key: 'knowhub-isolated-' + key + '-' + p['run_id'][:12]
                    for key in ['app', 'frontend', 'docreader']}
    target = {}
    # Exact names only; absence is recorded without creating a container.
    all_names = {record['Name'].lstrip('/') for record in inventory}
    for key, name in target_names.items():
        if name in all_names:
            target[key] = docker(name)
    target_binary = None
    if target.get('app', {}).get('State', {}).get('Running'):
        target_binary = run(['docker', 'exec', target['app']['Id'], 'sha256sum', '/proc/1/exe']).decode().split()[0]
    readiness = None
    if p['phase'] == 'verify':
        import urllib.request
        if set(target) != {'app', 'frontend', 'docreader'}:
            raise Blocked('EXACT_THREE_TARGET_COMPONENTS_REQUIRED')
        for record in target.values():
            target_ready(record)
        if staged is None:
            raise Blocked('VALIDATED_TARGET_IMAGES_NOT_STAGED')
        assert target['app']['Image'] == staged['images']['app']['id'] and target_binary == staged['binary_sha256']
        class NoRedirect(urllib.request.HTTPRedirectHandler):
            def redirect_request(self, req, fp, code, msg, headers, newurl):
                return None
        opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
        origin = p['readiness_origin']
        with opener.open(origin + '/health', timeout=5) as response:
            assert response.status == 200
        if old['source_id_local_sessions'] or len(old['auth_tokens']) != 1:
            raise Blocked('READINESS_REQUIRES_SUPPORTED_CURRENT_SESSION')
        access = old['auth_tokens'][0]
        if access['is_revoked'] or access['token_type'] != 'access_token' or parse_timestamp(
                access['expires_at']) <= parse_timestamp(old['server_now']):
            raise Blocked('READINESS_CURRENT_ACCESS_DENIED')
        token = access['token']
        request = urllib.request.Request(origin + '/api/v1/system/info', headers={'Authorization': 'Bearer ' + token})
        with opener.open(request, timeout=5) as response:
            assert response.status == 200
            content = response.read(65537)
            assert len(content) <= 65536
        info = json.loads(content)
        info = info.get('data', info)
        readiness = {'health_status': 200, 'info_status': 200,
                     'commit_id': info.get('commit_id'), 'db_version': str(info.get('db_version'))}
        # No persistent startup files are source-supported. Sample AFTER
        # readiness; a transient write-check remains a rejected observation.
        for leaf, value in file_roots.items():
            path = pathlib.Path(value)
            assert path.resolve() == path and not path.is_symlink() and path.stat().st_uid == os.geteuid()
            file_states[leaf] = empty_root_state(path, os.geteuid())
    output = {'observed_utc': datetime.datetime.now(datetime.timezone.utc).isoformat(),
              'components': components, 'postgres': {'id': pg['Id'], 'image': pg['Image']},
              'redis': {'id': redis['Id'], 'image': redis['Image'], 'sizes': sizes, 'clients': clients,
                        'configured_dbs': sorted(configured), 'consumers': consumers,
                        'candidates': candidates, 'selected': number},
              'running_old_apps': running, 'new_db_exists': exists, 'old': old, 'new': new,
              'file_roots': file_roots, 'file_states': file_states, 'bind_deltas': binds,
              'config_file_sha256': config_files,
              'stage': staged, 'target_names': target_names, 'target': target,
              'target_binary_sha256': target_binary,
              'inventory_bounds': inventory_bounds,
              'http_readiness': readiness,
              'installed_migrations': installed_migrations, 'migration_tools': migration_tools, 'migrate': migrate,
              'namespace_config': namespaces, 'resources': resources,
              'mysql_pid': run(['systemctl', 'show', 'mysql.service', '--property=MainPID', '--value']).decode().strip()}
    print(json.dumps(output))


def auth_checks(snapshot):
    """Validate current persisted identity/expiry without minting or refreshing a session."""
    data = snapshot['old']
    if any(len(data[key]) != 1 for key in ['tenants', 'users', 'tenant_members', 'auth_tokens']):
        raise Blocked('EXACT_IDENTITY_ROWS_REQUIRED')
    user, member, token = (data[key][0] for key in ['users', 'tenant_members', 'auth_tokens'])
    if (not user['is_active'] or user['deleted_at'] or member['status'] != 'active' or
            member['role'] not in ['owner', 'admin', 'contributor'] or user['tenant_id'] != TENANT or
            data['tenants'][0]['status'] != 'active' or data['tenants'][0]['deleted_at'] or
            token['is_revoked'] or token['token_type'] != 'access_token'):
        raise Blocked('CURRENT_AUTHORITY_DENIED')
    now = parse_timestamp(data['server_now'])
    if parse_timestamp(token['expires_at']) <= now:
        raise Blocked('CURRENT_TOKEN_EXPIRED_REINSPECT_AFTER_NORMAL_LOGIN')
    if data['source_id_local_sessions']:
        raise Blocked('LOCAL_SID_POLICY_CLOSURE_REQUIRES_EXACT_REVIEW_NO_SESSION_SHORTCUT')
    if token['session_id']:
        if len(data['source_id_sessions']) != 1 or len(data['external_identities']) != 1:
            raise Blocked('EXACT_EXTERNAL_IDENTITY_REQUIRED')
        session = data['source_id_sessions'][0]
        if session['revoked'] or not session['session_index_hash'] or \
                parse_timestamp(session['expires_at']) <= now:
            raise Blocked('CURRENT_EXTERNAL_SESSION_DENIED')
    if not data['models'] or len(data['models']) > 64:
        raise Blocked('BOUNDED_APPROVED_MODEL_SET_REQUIRED')
    ids = {model['id'] for model in data['models']}
    choices = [row['value'] for row in data['system_settings'] if row['key'].startswith('model.default.')]
    choices += list((data['tenants'][0].get('default_settings') or {}).values())
    if any(value and value not in ids for value in choices):
        raise Blocked('DEFAULT_MODEL_NOT_IN_CURRENT_APPROVED_SET')
    if not any(row['key'] == 'integration.feishu.personal_app' for row in data['system_settings']):
        raise Blocked('ENTERPRISE_FEISHU_APP_CONFIG_MISSING')
    config = snapshot['namespace_config']
    if set(config.get('RETRIEVE_DRIVER', '').split(',')) != {'postgres'} or \
            config.get('NEO4J_ENABLE', '').lower() == 'true' or any(
                value for key, value in config.items() if any(word in key.upper()
                for word in ['DSN', 'DATABASE_URL', 'PGVECTOR'])):
        raise Blocked('INDEPENDENT_STORE_NAMESPACE_REQUIRES_EXACT_ROOT_REVIEW')
    if data['tenants'][0]['retriever_engines'] not in [{'engines': []}, []]:
        raise Blocked('TENANT_RETRIEVER_OVERRIDE_REQUIRES_CURRENT_STORE_REVIEW')
    return {key: data[key] for key in ['tenants', 'users', 'tenant_members', 'auth_tokens', 'models',
                                      'system_settings', 'source_id_sessions', 'external_identities']}


def check_params(params, args, host):
    """Do not turn a caller-supplied manifest into an arbitrary SQL/host collector."""
    fixed = {'old_db': OLD_DB, 'pg': PG, 'redis': REDIS, 'parent': host.PARENT, 'settings': SETTING_KEYS,
             'tenant_columns': TENANT_COLUMNS, 'user_columns': USER_COLUMNS,
             'setting_columns': SETTING_COLUMNS, 'model_columns': MODEL_COLUMNS, 'empty_tables': EMPTY_TABLES,
             'old_sha': args.source_sha, 'target_sha': args.target_sha, 'resource_guard': host.resource_guard_source(),
             'endpoint_keys': ENDPOINT_KEYS, 'seed_tables': list(SEED_ROWS), 'readiness_origin': READINESS_ORIGIN}
    if any(params.get(key) != value for key, value in fixed.items()):
        raise Blocked('MANIFEST_FIXED_SCOPE_OR_COLLECTOR_DRIFT')
    if not re.fullmatch('[0-9a-f]{32}', params.get('run_id', '')) or \
            params.get('new_db') != 'asset_acceptance_' + params['run_id'] or \
            not re.fullmatch('[0-9a-f]{32}', params.get('token_md5', '')):
        raise Blocked('MANIFEST_NAMESPACE_OR_IDENTITY_SELECTOR_INVALID')
    if str(uuid.UUID(params['user_id'])) != params['user_id'] or params.get('new_redis_db') not in range(1, 15):
        raise Blocked('MANIFEST_USER_OR_REDIS_SCOPE_INVALID')
    expected_suffix = '' if args.stage_attempt == '1' else '-attempt-' + args.stage_attempt
    if params.get('stage_suffix') != expected_suffix:
        raise Blocked('MANIFEST_STAGE_ATTEMPT_MISMATCH')


def validate(phase, sealed, live):
    baseline = sealed['inventory']
    if live['postgres'] != baseline['postgres'] or live['redis']['id'] != baseline['redis']['id'] or \
            live['redis']['image'] != baseline['redis']['image'] or live['mysql_pid'] != '1518':
        raise Blocked('SHARED_CONTAINER_OR_MYSQL_IDENTITY_DRIFT')
    current = auth_checks(live)
    if digest(current) != sealed['whitelist_sha256']:
        raise Blocked('SOURCE_WHITELIST_OR_AUTHORITY_DRIFT_REINSPECT')
    if live['old']['schema'] != baseline['old']['schema'] or live['stage'] != baseline['stage']:
        raise Blocked('SOURCE_SCHEMA_OR_STAGED_IMAGE_DRIFT')
    if live['old']['database_info'] != baseline['old']['database_info']:
        raise Blocked('ORIGINAL_DATABASE_OWNER_LOCALE_OR_ACCESS_DRIFT')
    if live['config_file_sha256'] != baseline['config_file_sha256'] or live['bind_deltas'] != baseline['bind_deltas']:
        raise Blocked('CONFIG_BYTES_OR_FILE_BIND_PLAN_DRIFT')
    if not live['stage']:
        raise Blocked('VALIDATED_TARGET_IMAGES_NOT_STAGED')
    if live['stage']['migrations'] != live['installed_migrations']:
        raise Blocked('TARGET_MIGRATION_CHAIN_DIFF_REQUIRES_NEW_SCHEMA_REVIEW')
    elapsed = (parse_timestamp(live['old']['server_now']) - parse_timestamp(baseline['old']['server_now'])).total_seconds()
    if not 0 <= elapsed <= 3600:
        raise Blocked('MANIFEST_EXPIRED_REINSPECT')
    old = live['components']
    for key, original in baseline['components'].items():
        if old[key]['Id'] != original['Id'] or old[key]['Image'] != original['Image'] or \
                old[key]['Config'] != original['Config'] or sorted(old[key]['Mounts'], key=lambda m: m['Destination']) != \
                sorted(original['Mounts'], key=lambda m: m['Destination']):
            raise Blocked('ORIGINAL_RUNTIME_CONFIG_OR_MOUNT_DRIFT')
        expected_host = dict(original['HostConfig'])
        if phase in ['validate-cutover', 'verify']:
            expected_host['RestartPolicy'] = {'Name': 'no', 'MaximumRetryCount': 0}
        if old[key]['HostConfig'] != expected_host:
            raise Blocked('ORIGINAL_HOST_SETTINGS_DRIFT')
    number = sealed['params']['new_redis_db']
    configured, running = consumer_state(live['redis']['consumers'], phase, live['target'].get('app', {}),
                                         live['target_names']['app'], number)
    if number in [None, 0, 15] or number in configured:
        raise Blocked('REDIS_CONFIGURED_CONSUMER_COLLISION')
    if phase != 'verify' and (live['redis']['sizes'][str(number)] or str(number) in live['redis']['clients']):
        raise Blocked('REDIS_NOT_UNUSED')
    validate_file_policy(live, phase)
    new = live['new']
    if new['database_info'] != {**baseline['old']['database_info'], 'name': sealed['params']['new_db']}:
        raise Blocked('FRESH_DATABASE_OWNER_LOCALE_OR_ACCESS_MISMATCH')
    if new['schema'] != baseline['old']['schema']:
        raise Blocked('SCHEMA_VERSION_COLUMNS_CONSTRAINTS_INDEXES_TRIGGERS_FUNCTIONS_MISMATCH')
    if new['schema']['version'] != {'version': 3072, 'dirty': False}:
        raise Blocked('SCHEMA_3072_CLEAN_REQUIRED')
    if any(new['empty_counts'].values()):
        raise Blocked('FRESH_DATABASE_CONTAINS_BUSINESS_SOURCE_TASK_OR_PRIVATE_OAUTH_ROWS')
    validate_seeds(new, baseline['old']['server_now'])
    allowed_tables = set(current) | {'schema_migrations', 'storage_backends'} | set(SEED_ROWS)
    if new['all_table_counts'].get('schema_migrations') != 1 or any(
            count for table, count in new['all_table_counts'].items() if table not in allowed_tables):
        raise Blocked('NON_WHITELISTED_TABLE_ROWS_IN_FRESH_DATABASE')
    extras = set(new['extra_setting_keys'])
    rollout_key = 'usage.analytics.mcp_server_collecting_since'
    if phase != 'verify' and extras != {rollout_key}:
        raise Blocked('UNEXPECTED_FRESH_SETTINGS_OR_IMPORTED_CONTROL_ROWS')
    if phase == 'verify' and any(key != rollout_key and not key.startswith(
            'integration.feishu.automatic_service_v1') for key in extras):
        raise Blocked('UNEXPECTED_POST_START_CONFIGURATION_ROWS')
    for table, expected in current.items():
        expected_count = len(expected) + (len(extras) if table == 'system_settings' else 0)
        if new[table] != expected or new['bootstrap_counts'][table] != expected_count:
            raise Blocked('EXACT_DESTINATION_WHITELIST_MISMATCH_' + table.upper())
    backends = new['fresh_storage_backends']
    if phase != 'verify' and backends:
        raise Blocked('NO_HISTORICAL_STORAGE_BACKEND_COPY_ALLOWED')
    if phase == 'verify':
        prefix = dict(item.split('=', 1) for item in baseline['components']['app']['Config']['Env']
                      if '=' in item).get('LOCAL_STORAGE_PATH_PREFIX', '').strip()
        expected_config = {'path_prefix': prefix} if prefix else {}
        if len(backends) != 1 or any(backends[0].get(key) != value for key, value in {
                'tenant_id': 10031, 'provider': 'local', 'source': 'env', 'status': 'active',
                'legacy_alias': True, 'deleted_at': None, 'config': expected_config}.items()):
            raise Blocked('FRESH_ENV_LOCAL_BACKEND_IDENTITY_MISMATCH')
        binding = new['tenant_storage_binding']
        if not binding or binding['default_storage_backend_id'] != backends[0]['id'] or binding['storage_used'] != 0:
            raise Blocked('FRESH_TENANT_STORAGE_BINDING_MISMATCH')
    if new['bootstrap_counts']['source_id_local_sessions']:
        raise Blocked('UNREVIEWED_LOCAL_SESSION_ROWS')
    if phase == 'validate-prepare':
        if live['target'] or running != [old['app']['Id']]:
            raise Blocked('PREPARE_REQUIRES_ORIGINAL_SOLE_APP_AND_NO_TARGET_CONTAINERS')
        return
    if any(record['State']['Running'] for record in old.values()) or running:
        raise Blocked('OLD_COMPONENTS_MUST_BE_STOPPED')
    if any(record['HostConfig']['RestartPolicy']['Name'] != 'no' for record in old.values()):
        raise Blocked('OLD_COMPONENTS_MUST_NOT_AUTOMATICALLY_RESTART')
    if phase == 'validate-cutover':
        if live['target']:
            raise Blocked('UNKNOWN_PARTIAL_TARGET_CONTAINERS_NO_AUTOMATIC_RESUME')
        return
    if set(live['target']) != {'app', 'frontend', 'docreader'}:
        raise Blocked('EXACT_THREE_TARGET_COMPONENTS_REQUIRED')
    if live['target_binary_sha256'] != live['stage']['binary_sha256']:
        raise Blocked('TARGET_RUNNING_PROCESS_BINARY_MISMATCH')
    if live['http_readiness'] != {'health_status': 200, 'info_status': 200,
                                  'commit_id': sealed['params']['target_sha'], 'db_version': '3072'}:
        raise Blocked('TARGET_HTTP_SOURCE_SCHEMA_READINESS_MISMATCH')
    for component, target in live['target'].items():
        target_ready(target)
        prior = baseline['components'][component]
        expected = dict(prior['Config'])
        expected.pop('Hostname', None)
        actual = dict(target['Config'])
        actual.pop('Hostname', None)
        expected['Image'] = actual.get('Image')  # actual immutable image ID is checked separately below
        expected['Labels'] = {**expected.get('Labels', {}),
                              'knowhub.asset-application': sealed['params']['target_sha'],
                              'org.opencontainers.image.revision': sealed['params']['target_sha']}
        values = dict(item.split('=', 1) for item in expected['Env'] if '=' in item)
        values['KNOWHUB_SOURCE_SHA'] = sealed['params']['target_sha']
        if component == 'app':
            values.update(DB_NAME=sealed['params']['new_db'], REDIS_DB=str(number),
                          FEISHU_SYNC_SOURCE_SHA=sealed['params']['target_sha'])
        if component == 'frontend':
            values['APP_HOST'] = live['target_names']['app']
        expected['Env'] = sorted(key + '=' + value for key, value in values.items())
        actual['Env'] = sorted(actual['Env'])
        if actual != expected or target['Image'] != live['stage']['images'][component]['id']:
            raise Blocked('TARGET_PINNED_RUNTIME_OR_EXACT_CONFIG_DELTA_MISMATCH')
        mounts = [dict(mount) for mount in prior['Mounts']]
        changes = baseline['bind_deltas'][component]
        for mount in mounts:
            if mount['Destination'] in changes:
                mount['Source'] = changes[mount['Destination']]['new']
        if sorted(target['Mounts'], key=lambda m: m['Destination']) != sorted(mounts, key=lambda m: m['Destination']):
            raise Blocked('TARGET_EXACT_FILE_MOUNT_DELTA_MISMATCH')
        settings = dict(prior['HostConfig'])
        binds = list(settings.get('Binds') or [])
        for index, binding in enumerate(binds):
            source, destination, *mode = binding.split(':')
            if destination in changes:
                if source != changes[destination]['old']:
                    raise Blocked('ORIGINAL_HOST_BIND_SOURCE_DRIFT')
                binds[index] = ':'.join([changes[destination]['new'], destination, *mode])
        settings['Binds'] = binds or None
        if target['HostConfig'] != settings:
            raise Blocked('TARGET_HOST_NETWORK_SECURITY_RESOURCE_OR_BIND_SETTINGS_DRIFT')
        if set(target['NetworkSettings']['Networks']) != set(prior['NetworkSettings']['Networks']):
            raise Blocked('TARGET_NETWORK_IDENTITY_DRIFT')
        for network, attached in target['NetworkSettings']['Networks'].items():
            original = prior['NetworkSettings']['Networks'][network]
            def aliases(entry):
                return {value for value in entry.get('Aliases') or [] if not re.fullmatch('[0-9a-f]{12,64}', value)}
            if aliases(attached) != aliases(original) | {live['target_names'][component]} or \
                    attached['NetworkID'] != original['NetworkID']:
                raise Blocked('TARGET_ROUTING_ALIAS_DRIFT')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('phase', choices=PHASES)
    parser.add_argument('--source-sha', required=True, help='exact original running source SHA')
    parser.add_argument('--target-sha', required=True, help='exact validated staged target source SHA')
    parser.add_argument('--stage-attempt', default='1')
    parser.add_argument('--output-dir', type=Path, required=True, help='existing private directory outside repository')
    parser.add_argument('--manifest', type=Path)
    parser.add_argument('--manifest-sha256')
    parser.add_argument('--lease-pid', type=int, help='actual root lease-holding process PID; validators check /proc/locks')
    args = parser.parse_args()
    for sha in [args.source_sha, args.target_sha]:
        if not re.fullmatch('[0-9a-f]{40}', sha):
            parser.error('exact lowercase full source SHAs required')
    if not re.fullmatch('[1-9][0-9]{0,2}', args.stage_attempt):
        parser.error('bounded numeric staging attempt required')
    root = Path(__file__).resolve().parents[2]
    ancestry = subprocess.run(['git', 'merge-base', '--is-ancestor', args.source_sha, args.target_sha],
                              cwd=root, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    if ancestry.returncode:
        parser.error('target must be a known descendant of the protected original source; no older binary rollback')
    output = args.output_dir.resolve(strict=True)
    if not output.is_dir() or output == root or root in output.parents:
        parser.error('output must be an existing outside-repository directory')
    receipt = {'phase': args.phase, 'status': 'NOT_RUN', 'model': 'UNKNOWN',
               'source_sha': args.source_sha, 'target_sha': args.target_sha,
               'scope': 'read-only phase validation; no initialization/cutover/acceptance approval'}
    # Import only at runtime. AST/compile checks require no DPAPI/SSH or third-party imports.
    import knowledge_asset_acceptance as acceptance
    import upstream_v091_test_host as host

    sealed = None
    live = None
    try:
        if args.phase != 'inspect':
            if not args.manifest or not re.fullmatch('[0-9a-f]{64}', args.manifest_sha256 or ''):
                raise Blocked('SEALED_MANIFEST_AND_EXPECTED_DIGEST_REQUIRED')
            sealed = json.loads(acceptance.crypto.crypt(args.manifest.read_bytes(), False))
            if digest(sealed) != args.manifest_sha256 or sealed['params']['old_sha'] != args.source_sha or \
                    sealed['params']['target_sha'] != args.target_sha:
                raise Blocked('MANIFEST_DIGEST_OR_SOURCE_PIN_MISMATCH')
            params = sealed['params']
            check_params(params, args, host)
            if not args.lease_pid or args.lease_pid < 2:
                raise Blocked('ROOT_HELD_EXECUTION_LEASE_REQUIRED')
            params = {**params, 'phase': args.phase, 'lease_pid': args.lease_pid}
        else:
            stored = json.loads(acceptance.crypto.crypt(acceptance.PRIVATE.read_bytes(), False))
            login = stored['login']
            uid = str(uuid.UUID(login['user']['id']))
            run_id = uuid.uuid4().hex
            params = {'old_sha': args.source_sha, 'target_sha': args.target_sha, 'user_id': uid,
                      'token_md5': hashlib.md5(login['token'].encode(), usedforsecurity=False).hexdigest(),
                      'run_id': run_id, 'new_db': 'asset_acceptance_' + run_id, 'old_db': OLD_DB,
                      'new_redis_db': None, 'parent': host.PARENT, 'pg': PG, 'redis': REDIS,
                      'stage_suffix': '' if args.stage_attempt == '1' else '-attempt-' + args.stage_attempt,
                      'settings': SETTING_KEYS, 'tenant_columns': TENANT_COLUMNS,
                      'user_columns': USER_COLUMNS, 'setting_columns': SETTING_COLUMNS, 'model_columns': MODEL_COLUMNS,
                      'empty_tables': EMPTY_TABLES, 'phase': 'inspect',
                      'endpoint_keys': ENDPOINT_KEYS, 'seed_tables': list(SEED_ROWS), 'readiness_origin': READINESS_ORIGIN,
                      'resource_guard': host.resource_guard_source()}
            stored = login = None
        definitions = '\n'.join(inspect.getsource(function) for function in [
            Blocked, parse_timestamp, published_bindings, service_endpoint, classify_consumers,
            consumer_state, target_ready, empty_root_state, collect_inventory, remote_probe])
        code = 'PARAMS=' + repr(params) + '\n' + definitions + '''
try:
    remote_probe()
except Exception as error:
    import json, traceback
    frame = next(f for f in reversed(traceback.extract_tb(error.__traceback__)) if f.filename == '<string>')
    print(json.dumps({'probe_error': type(error).__name__, 'function': frame.name, 'line': frame.lineno,
                      'safe_code': str(error) if isinstance(error, Blocked) else None}))
'''
        ast.parse(code)
        with host.connect() as client:
            live = json.loads(host.execute(client, code, 180))
        if 'probe_error' in live:
            if re.fullmatch('[A-Z_]+', live.get('safe_code') or ''):
                raise Blocked(live['safe_code'])
            raise Blocked('REMOTE_READ_CHECK_' + live['probe_error'] + '_LINE_' + str(live['line']))
        if args.phase == 'inspect':
            params['new_redis_db'] = live['redis']['selected']
            sealed = {'format': 1, 'params': params, 'inventory': live}
            if live['running_old_apps'] != [live['components']['app']['Id']] or live['target'] or not all(
                    component['State']['Running'] for component in live['components'].values()):
                raise Blocked('INSPECT_REQUIRES_EXACT_CURRENT_SOLE_ORIGINAL_STACK')
            sealed['whitelist_sha256'] = digest(auth_checks(live))
            if live['new_db_exists'] or set(live['file_states'].values()) != {'absent'} or not live['redis']['selected']:
                raise Blocked('PROPOSED_FRESH_DB_REDIS_FILE_NAMESPACE_COLLISION')
            if live['mysql_pid'] != '1518':
                raise Blocked('MYSQL_BASELINE_PID_MISMATCH')
            if live['stage'] and live['stage']['migrations'] != live['installed_migrations']:
                raise Blocked('TARGET_MIGRATION_CHAIN_DIFF_REQUIRES_NEW_SCHEMA_REVIEW')
            receipt['status'] = 'PARTIAL' if live['stage'] is None else 'PASS'
            receipt['target_stage'] = 'NOT_RUN' if live['stage'] is None else 'PINNED'
        else:
            validate(args.phase, sealed, live)
            receipt['status'] = 'PASS'
        receipt.update(run_id=params['run_id'], proposed_database=params['new_db'],
                       proposed_redis_db=params['new_redis_db'], proposed_file_roots=live['file_roots'],
                       schema_sha256=digest(live['old']['schema']), whitelist_sha256=sealed['whitelist_sha256'],
                       old_redis_key_counts={key: live['redis']['sizes'][key] for key in ['0', '15']},
                       observed_utc=live['observed_utc'], bind_deltas=live['bind_deltas'],
                       inventory_bounds=live['inventory_bounds'],
                       config_file_sha256=live['config_file_sha256'],
                       migration_tool=live['migrate'] or sealed['inventory']['migrate'],
                       migration_files_sha256=digest(live['installed_migrations']),
                       whitelist_counts={key: len(value) for key, value in auth_checks(live).items()})
        if args.phase == 'inspect':
            path = output / ('isolation-manifest-' + params['run_id'] + '.dpapi')
            with path.open('xb') as stream:
                stream.write(acceptance.crypto.crypt(json.dumps(sealed).encode(), True))
            receipt.update(private_manifest=str(path), manifest_sha256=digest(sealed))
        else:
            path = output / ('isolation-observation-' + args.phase + '-' + uuid.uuid4().hex + '.dpapi')
            with path.open('xb') as stream:
                stream.write(acceptance.crypto.crypt(json.dumps(live).encode(), True))
            receipt['private_observation'] = str(path)
    except Blocked as error:
        receipt.update(status='BLOCKED', code=str(error))
    except Exception as error:
        receipt.update(status='BLOCKED', code='UNKNOWN_OR_PARTIAL_READ_RESULT', error_type=type(error).__name__)
    # A rejected inventory is evidence too: retain it encrypted, never overwrite
    # an earlier failure or quietly replace it with a later successful report.
    if args.phase == 'inspect' and sealed is not None and 'private_manifest' not in receipt:
        path = output / ('isolation-blocked-manifest-' + uuid.uuid4().hex + '.dpapi')
        with path.open('xb') as stream:
            stream.write(acceptance.crypto.crypt(json.dumps(sealed).encode(), True))
        receipt.update(private_manifest=str(path), manifest_sha256=digest(sealed))
    if args.phase != 'inspect' and live is not None and 'probe_error' not in live and 'private_observation' not in receipt:
        path = output / ('isolation-blocked-observation-' + uuid.uuid4().hex + '.dpapi')
        with path.open('xb') as stream:
            stream.write(acceptance.crypto.crypt(json.dumps(live).encode(), True))
        receipt['private_observation'] = str(path)
    path = output / ('isolation-' + args.phase + '-' + uuid.uuid4().hex + '.json')
    with path.open('x', encoding='utf-8') as stream:
        json.dump(receipt, stream, indent=2)
    print(json.dumps({**receipt, 'receipt_path': str(path)}))
    return 0 if receipt['status'] == 'PASS' else 2


if __name__ == '__main__':
    raise SystemExit(main())
