"""Immutable component admission and serialized retention configuration updates.

No Docker/HTTP/deletion operations live here. Approval is a root-owned input,
not a conclusion inferred from a deployment receipt or a report hash.
"""
from contextlib import contextmanager
import datetime as dt
import hashlib
import json
import os
from pathlib import Path
import re
import socket
import stat
import time
import uuid

PARTS = ('app', 'frontend')
# The publisher omits all write diagnostics from the persisted payload.
# Do not normalize a console object into a purported original.
WRITE_DIAGNOSTICS = frozenset({
    'receipt_written', 'shared_receipt_written', 'failure_receipt_written',
    'receipt_write_error', 'failure_receipt_error', 'receipt_finalize_error',
    'refused_without_receipt', 'refusal_reason',
})
REVISION = 'org.opencontainers.image.revision'


def require(ok, reason):
    if not ok:
        raise ValueError('component admission: ' + reason)


def unique_fields(pairs):
    result = {}
    for key, value in pairs:
        require(key not in result, 'duplicate JSON field')
        result[key] = value
    return result


def parse(raw):
    value = json.loads(raw, object_pairs_hook=unique_fields)
    require(isinstance(value, dict), 'JSON object required')
    return value


def sha256(raw):
    return hashlib.sha256(raw).hexdigest()


def digest(value):
    require(isinstance(value, str) and re.fullmatch('[a-f0-9]{64}', value), 'digest')
    return value


def timestamp(value):
    require(isinstance(value, str), 'timestamp')
    parsed = dt.datetime.fromisoformat(value.replace('Z', '+00:00'))
    require(parsed.tzinfo is not None and parsed.utcoffset() == dt.timedelta(0)
            and 0 < parsed.timestamp() <= time.time(), 'UTC timestamp')
    return parsed.timestamp()


def canonical(path):
    path = Path(path)
    require(path.is_absolute() and path.resolve(strict=True) == path, 'canonical path')
    return path


def root_owned(st):
    return st.st_uid == 0


def private_directory(path):
    path = canonical(path)
    st = path.lstat()
    require(stat.S_ISDIR(st.st_mode), 'directory required')
    if os.name == 'posix':
        require(root_owned(st) and not st.st_mode & 0o022, 'unsafe directory owner/mode')
    return path


def private_bytes(path):
    path = canonical(path)
    fd = os.open(str(path), os.O_RDONLY | getattr(os, 'O_NOFOLLOW', 0) | getattr(os, 'O_NONBLOCK', 0) | getattr(os, 'O_BINARY', 0))
    try:
        st = os.fstat(fd)
        require(stat.S_ISREG(st.st_mode) and st.st_nlink == 1 and st.st_size <= 256 * 1024,
                'unsafe evidence file')
        if os.name == 'posix':
            require(root_owned(st) and stat.S_IMODE(st.st_mode) == 0o600,
                    'evidence must be root0600')
        with os.fdopen(fd, 'rb', closefd=False) as stream:
            data = stream.read(256 * 1024 + 1)
            after = os.fstat(fd)
            require(len(data) == st.st_size == after.st_size and st.st_mtime_ns == after.st_mtime_ns
                    and st.st_ctime_ns == after.st_ctime_ns and os.path.samestat(after, path.lstat()),
                    'unsafe evidence file')
            return data
    finally:
        os.close(fd)


class Evidence:
    """Remember every original byte read; recheck it before mutation or CAS."""
    def __init__(self):
        self.originals = {}
        self.snapshots = {}

    def observe(self, name, value):
        # Freeze values even when a runtime provider reuses mutable objects.
        snapshot = json.dumps(value, sort_keys=True)
        require(self.snapshots.setdefault(name, snapshot) == snapshot, name + ' changed')

    def read(self, path, *, private=True):
        path = canonical(path)
        if private:
            raw = private_bytes(path)
            st = path.lstat()
            self.observe('file identity ' + str(path), (st.st_dev, st.st_ino))
        else:
            flags = os.O_RDONLY | getattr(os, 'O_NOFOLLOW', 0) | getattr(os, 'O_NONBLOCK', 0)
            fd = os.open(path, flags | getattr(os, 'O_BINARY', 0))
            try:
                st = os.fstat(fd)
                limit = 2 * 1024**2
                require(stat.S_ISREG(st.st_mode) and st.st_size <= limit, 'unsafe scanned receipt')
                with os.fdopen(fd, 'rb', closefd=False) as stream:
                    raw = stream.read(limit + 1)
                after = os.fstat(fd)
                require(len(raw) == st.st_size == after.st_size and st.st_mtime_ns == after.st_mtime_ns
                        and st.st_ctime_ns == after.st_ctime_ns and os.path.samestat(after, path.lstat()),
                        'scanned receipt changed during read')
                self.observe('file identity ' + str(path), (st.st_dev, st.st_ino))
            finally:
                os.close(fd)
        previous = self.originals.setdefault(path, (raw, private))
        require(previous[0] == raw, 'original changed during admission')
        if private and not previous[1]:
            self.originals[path] = (raw, True)
        return raw

    def document(self, directory, value, suffix='.json'):
        path = private_directory(directory) / (digest(value) + suffix)
        raw = self.read(path)
        require(sha256(raw) == value, 'evidence hash mismatch')
        return parse(raw) if suffix == '.json' else raw

    def unchanged(self):
        for path, (raw, private) in self.originals.items():
            require(self.read(path, private=private) == raw, 'original changed before mutation')


@contextmanager
def execution_lock(state_dir):
    """The same inode/path is used by cleanup and config update; never unlink it."""
    state = Path(state_dir)
    state.mkdir(mode=0o700, parents=True, exist_ok=True)
    private_directory(state)
    path = state / 'execution.lock'
    fd = os.open(str(path), os.O_RDWR | os.O_CREAT | getattr(os, 'O_NOFOLLOW', 0), 0o600)
    try:
        st = os.fstat(fd)
        require(stat.S_ISREG(st.st_mode) and st.st_nlink == 1, 'unsafe execution lock')
        if os.name == 'posix':
            require(root_owned(st) and stat.S_IMODE(st.st_mode) == 0o600, 'unsafe execution lock mode')
            import fcntl
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        else:
            import msvcrt
            if st.st_size == 0:
                os.write(fd, b'0')
            os.lseek(fd, 0, os.SEEK_SET)
            msvcrt.locking(fd, msvcrt.LK_NBLCK, 1)
        require(path.stat().st_ino == os.fstat(fd).st_ino, 'execution lock replaced')
        yield
    finally:
        os.close(fd)


def protections(config):
    out = {}
    for key in ('extra_protected_paths', 'extra_protected_images'):
        values = config.get(key, [])
        require(type(values) is list and all(isinstance(x, str) for x in values)
                and len(set(values)) == len(values), 'protection list')
        out[key] = values
    return out


def protection_hash(config):
    return sha256(json.dumps(protections(config), sort_keys=True).encode())


def _release_dir(value, config):
    require(isinstance(value, str), 'release directory')
    path = canonical(value)
    require(str(path) == value and path.is_dir()
            and any(Path(root) in path.parents for root in config['scan_roots']), 'rollback directory')
    return path


def _report_text(raw):
    try:
        value = raw.decode('utf-8-sig')
    except UnicodeDecodeError as exc:
        raise ValueError('component admission: invalid evidence report text') from exc
    require(any(c.isalnum() for c in value)
            and all(c.isprintable() or c in '\t\r\n' for c in value), 'empty or invalid evidence report')
    return value


def _history_protection(item, config, evidence, directory, deployed):
    # The pinned record authorizes preservation only. Its release inventory is
    # reviewed separately from any business acceptance, including off-directory assets.
    inventory = evidence.document(directory, item['retention_inventory_sha256'])
    require(set(inventory) == {'format', 'host', 'components', 'inventory_complete',
                               'extra_protected_paths', 'extra_protected_images', 'report_sha256'}
            and inventory['format'] == 'component-retention-inventory-v1'
            and inventory['host'] == item['host'] and inventory['components'] == item['components']
            and inventory['inventory_complete'] is True, 'historical protection inventory')
    configured = protections(config)
    for key, values in protections(inventory).items():
        require(set(values).issubset(configured[key]), 'historical protection not in config')
    report = parse(_report_text(evidence.document(directory, inventory['report_sha256'], '.report')))
    scope = {key: inventory[key] for key in ('host', 'components', 'extra_protected_paths', 'extra_protected_images')}
    require(set(report) == {'format', 'scope', 'reviewer', 'reviewed_utc', 'evidence_sha256'}
            and report['format'] == 'component-retention-review-v1'
            and report['scope'] == scope and isinstance(report['reviewer'], str)
            and any(c.isalnum() for c in report['reviewer'])
            and timestamp(report['reviewed_utc']) >= deployed, 'invalid historical protection review')
    attachments = report['evidence_sha256']
    require(type(attachments) is list and attachments and all(isinstance(ref, str) for ref in attachments)
            and len(set(attachments)) == len(attachments), 'missing historical protection evidence')
    for ref in attachments:
        _report_text(evidence.document(directory, ref, '.report'))


SINGLE = 'latest-verified-backup-v1'


def single(config):
    policy = config.get('retention_policy')
    if 'retention_policy' not in config:
        return False
    require(policy == SINGLE and type(config.get('rollback_groups')) is int
            and config['rollback_groups'] == 1 and config.get('backup_days') == 30
            and 'derived_pair_bundle' not in config and 'component_release_sha256' in config,
            'single policy binding')
    return True


def single_current_proof(proof):
    """Final release proof: original APP ingress is restored, never still closed."""
    fields = set(('db_identity_sha256 schema schema_dirty verified_utc frontend_revision '
                  'app frontend app_receipt_sha256 frontend_receipt_sha256 auth health '
                  'old_app_stopped opening_authorized queue_verified route_released '
                  'protected_unchanged direct_app_restored direct_app_scope_unchanged').split())
    require(type(proof) is dict and set(proof) == fields, 'current proof fields')
    require(proof['direct_app_restored'] is True and proof['direct_app_scope_unchanged'] is True,
            'current direct app ingress')


def single_history(bundle, directory, records, evidence, timeline, selected, origins,
                   revisions, source_trees, check_live):
    """The independently pinned publisher ledger includes facts, not historical approvals."""
    journal = evidence.document(directory, bundle['ledger_sha256'])
    require(set(journal) == {'host', 'events', 'inventory'} and journal['host'] == bundle['host'],
            'publisher ledger')
    events = journal['events']
    require(isinstance(events, list) and events[:2] == timeline and len(events) >= 2,
            'latest two releases required')
    receipts = {}
    inventory = {}
    image_sources = {}
    for row in records:
        path = canonical(row['path'])
        if not check_live and str(path) not in journal['inventory']:
            continue
        data = row['data']
        raw = evidence.read(path, private=False)
        ref = sha256(raw)
        require(ref not in receipts and str(path) not in inventory and parse(raw) == data,
                'duplicate or changed receipt')
        inventory[str(path)] = ref
        receipts[ref] = (path, data)
        source = data.get('source_sha')
        if 'source_tree' in data:
            tree = data['source_tree']
            require(isinstance(tree, str) and re.fullmatch('[a-f0-9]{40}', tree)
                    and source_trees.setdefault(source, tree) == tree, 'scanned receipt tree conflict')
    require(inventory == journal['inventory'], 'unreviewed receipt inventory')
    previous = None
    used = set()
    pairs = set()
    for pair in reversed(events):
        require(type(pair) is dict and set(pair) == set(PARTS)
                and all(digest(pair[p]) in receipts for p in PARTS), 'event references')
        current = {}
        for part in PARTS:
            ref = pair[part]
            path, data = receipts[ref]
            require(path.name.endswith('replacement-result.json') and evidence.read(path) == evidence.originals[path][0]
                    and data.get('passed') is True and data.get('rollback_performed') is False
                    and data.get('global_pass') is False and data.get('online_validation') == 'ROOT_PENDING'
                    and data.get('status') == part.upper() + '_REPLACED_ONLINE_VALIDATION_ROOT_PENDING'
                    and type(data.get('schema')) is int and data.get('schema') in (3074, 3077) and data.get('schema_dirty') is False
                    and not WRITE_DIAGNOSTICS.intersection(data) and not data.get('synthetic')
                    and re.fullmatch('[a-f0-9]{40}', data['source_sha']) and 'source_tree' in data
                    and set(data[part]) == {'id', 'image'} and re.fullmatch('[a-f0-9]{64}', data[part]['id'])
                    and re.fullmatch('sha256:[a-f0-9]{64}', data[part]['image']), 'native event')
            if part == 'app':
                require(data.get('scope') == 'APP_ONLY_REPLACEMENT_NO_ONLINE_PASS'
                        and data.get('phase') == 'completed' and data.get('stage_receipt_verified') is True
                        and data.get('new_image_verified') is True, 'app event')
            else:
                require(data.get('scope') == 'FRONTEND_ONLY_NO_BROWSER_PASS', 'frontend event')
                digest(data['journal_sha256'])
            if ref in origins:
                require(origins[ref] == path.parent, 'receipt directory')
            image = data[part]['image']
            require(revisions.setdefault((part, data['source_sha']), image) == image
                    and image_sources.setdefault(image, data['source_sha']) == data['source_sha'],
                    'event revision conflict')
            current[part] = data
        key = tuple(current[p][p]['image'] for p in PARTS)
        require(key not in pairs and len(set(key)) == 2, 'duplicate event')
        pairs.add(key)
        times = {p: timestamp(current[p]['finished_utc']) for p in PARTS}
        if previous is None:
            require(times['app'] != times['frontend'], 'ambiguous anchor time')
            if times['app'] > times['frontend']:
                require(current['app']['frontend_revision'] == current['frontend']['source_sha'],
                        'frontend at anchor')
            anchor = max(times.values())
        else:
            changed = [p for p in PARTS if pair[p] != previous[p]]
            require(len(changed) == 1 and pair[changed[0]] not in used
                    and times[changed[0]] > last and key[PARTS.index(changed[0])] != last_key[PARTS.index(changed[0])]
                    and current['app']['schema'] >= last_schema, 'event order or downgrade')
            if changed[0] == 'app':
                require(current['app']['frontend_revision'] == current['frontend']['source_sha'],
                        'frontend at app replacement')
        require(current['frontend']['schema'] <= current['app']['schema'], 'frontend schema')
        last, last_key, last_schema = max(times.values()), key, current['app']['schema']
        previous = pair
        used.update(pair.values())
    for ref, (path, data) in receipts.items():
        if ref in used:
            continue
        if path.name.endswith('replacement-result.json'):
            require(timestamp(data['finished_utc']) < anchor and
                    (data.get('status') == 'FAILED_OR_UNKNOWN_REQUIRES_READONLY_RECONCILIATION'
                     and data.get('passed') is False or data.get('passed') is True
                     and data.get('status') in {p.upper() + '_REPLACED_ONLINE_VALIDATION_ROOT_PENDING' for p in PARTS}),
                    'unbound native event')
        else:
            require(path.name == 'deploy-status.json' and data.get('online_validation') != 'ROOT_PENDING'
                    and not str(data.get('status', '')).endswith('_REPLACED_ONLINE_VALIDATION_ROOT_PENDING')
                    and (type(data.get('passed')) is bool or 'error' in data), 'unknown legacy receipt')
        for p in PARTS:
            expected = revisions.get((p, data.get('source_sha')))
            if expected:
                values = [data.get('images', {}).get(p), data.get(p, {}).get('image'),
                          data.get('runtime', {}).get(p, {}).get('image'),
                          data.get('runtime' if p == 'app' else 'frontend_runtime', {}).get('image')]
                require(expected in values and all(v in (None, expected) for v in values),
                        'scanned receipt conflict')
    require(selected[0]['finished'] >= selected[1]['finished'], 'acceptance order')
    proof = evidence.document(directory, bundle['current_sha256'])
    single_current_proof(proof)
    require(not proof.get('synthetic') and digest(proof['db_identity_sha256']) == digest(bundle['db_identity_sha256'])
            and type(proof['schema']) is int and proof['schema_dirty'] is False and proof['schema'] == last_schema == bundle['schema']
            and proof['frontend_revision'] == current['frontend']['source_sha']
            and all(proof[p] == current[p][p] and proof[p + '_receipt_sha256'] == timeline[0][p] for p in PARTS)
            and all(proof[k] is True for k in ('auth', 'health', 'old_app_stopped', 'opening_authorized',
                                               'queue_verified', 'route_released', 'direct_app_restored',
                                               'direct_app_scope_unchanged',
                                               'protected_unchanged'))
            and last <= timestamp(proof['verified_utc']) <= selected[0]['finished'] <= timestamp(bundle['reviewed_utc']),
            'current database or runtime proof')
    require(isinstance(bundle['reviewer'], str) and any(c.isalnum() for c in bundle['reviewer']),
            'named migration reviewer')
    _report_text(evidence.document(directory, bundle['report_sha256'], '.report'))
    selected[1]['backup_only'] = True
    selected[1]['deployment_schema'] = receipts[timeline[1]['app']][1]['schema']
    return journal



def component_chain(config, live, images, records, evidence, *, check_live=True):
    directory = config.get('component_release_directory', '/etc/knowhub/component-releases')
    bundle = evidence.document(directory, config['component_release_sha256'])
    host = socket.gethostname()
    one = single(config)
    if one:
        require(set(bundle) == {'format', 'host', 'releases', 'schema', 'ledger_sha256', 'current_sha256',
                                'db_identity_sha256', 'protection_sha256', 'reviewer', 'reviewed_utc',
                                'report_sha256', 'delta', 'archive_files', 'retire_images'}
                and bundle['format'] == SINGLE and bundle['host'] == host and type(bundle['schema']) is int
                and bundle['schema'] in (3074, 3077)
                and type(bundle['releases']) is list and len(bundle['releases']) == 2
                and bundle['protection_sha256'] == protection_hash(config), 'single bundle')
    else:
        require(set(bundle) == {'format', 'host', 'releases', 'legacy_pin', 'legacy_current',
                                'legacy_groups', 'legacy_dirs', 'protection_sha256', 'schema'}, 'bundle fields')
        require(bundle['format'] in ('component-chain-v2', 'component-chain-v3') and bundle['host'] == host
                and bundle['schema'] == 3074, 'bundle identity/schema')
        require(bundle['legacy_pin'] == config.get('derived_pair_bundle', {}).get('sha256'), 'legacy pin')
        require(bundle['protection_sha256'] == protection_hash(config), 'protection drift')
        require(type(bundle['releases']) is list and len(bundle['releases']) >= config['rollback_groups'] + 1,
                'component rollback depth')
        require(type(bundle['legacy_groups']) is list and len(bundle['legacy_groups']) >= config['rollback_groups'] + 1,
                'legacy rollback depth')
        require(type(bundle['legacy_dirs']) is list, 'legacy directories')
        require(len({json.dumps(g, sort_keys=True) for g in bundle['legacy_groups']}) == len(bundle['legacy_groups'])
                and len(set(bundle['legacy_dirs'])) == len(bundle['legacy_dirs']), 'duplicate legacy protection')
        require(isinstance(bundle['legacy_current'], dict) and set(bundle['legacy_current']) == set(PARTS),
                'legacy current pair')
    selected, dirs, seen, revisions, previous, observations, source_trees = [], [], set(), {}, {}, [], {}
    timeline, origins, deployments = [], {}, {}
    newer = time.time()
    accepted_count = 0
    for ref in bundle['releases']:
        final = evidence.document(directory, ref)
        identity_fields = {'format', 'host', 'components'}
        protected_only = final.get('format') == 'component-protection-v1'
        require(final.get('host') == host and isinstance(final.get('components'), dict)
                and set(final['components']) == set(PARTS), 'release identity')
        if protected_only:
            require(bundle['format'] == 'component-chain-v3' and selected
                    and set(final) == identity_fields | {'retention_inventory_sha256'},
                    'historical protection only')
        else:
            require(set(final) == identity_fields | {'accepted_utc', 'pair_verified'}
                    and final['format'] == 'component-acceptance-v1' and final['pair_verified'] is True,
                    'final acceptance')
            finished = timestamp(final['accepted_utc'])
            if bundle['format'] == 'component-chain-v2':
                require(finished < newer, 'release order')
                newer = finished
            accepted_count += 1
        pair, sources, observed = {}, {}, {}
        for part in PARTS:
            item = final['components'][part]
            fields = {'receipt', 'source_sha', 'source_tree', 'container_id', 'image', 'release_dir'}
            if not protected_only:
                fields.update(('verified', 'verification_sha256'))
            require(isinstance(item, dict) and set(item) == fields
                    and (protected_only or item['verified'] is True), 'component acceptance')
            source, tree, cid, image = (item[k] for k in ('source_sha', 'source_tree', 'container_id', 'image'))
            require(all(isinstance(x, str) for x in (source, tree, cid, image))
                    and re.fullmatch('[a-f0-9]{40}', source) and re.fullmatch('[a-f0-9]{40}', tree)
                    and re.fullmatch('[a-f0-9]{64}', cid) and re.fullmatch('sha256:[a-f0-9]{64}', image),
                    'component identity')
            receipt = evidence.document(directory, item['receipt'])
            deployed = timestamp(receipt['finished_utc'])
            require(deployments.setdefault((receipt.get('status'), deployed), item['receipt']) == item['receipt'],
                    'conflicting deployment event')
            if part in previous:
                prev_time, prev_ref = previous[part]
                require(deployed < prev_time or item['receipt'] == prev_ref, 'receipt order')
            previous[part] = (deployed, item['receipt'])
            require(receipt.get('source_sha') == source and receipt.get('source_tree') == tree
                    and receipt.get(part) == {'id': cid, 'image': image}
                    and receipt.get('passed') is True and receipt.get('rollback_performed') is False
                    and WRITE_DIAGNOSTICS.isdisjoint(receipt)
                    and (receipt.get('schema') in (3074, 3077) if one else receipt.get('schema') == bundle['schema'])
                    and receipt.get('schema_dirty') is False
                    and receipt.get('global_pass') is False and receipt.get('online_validation') == 'ROOT_PENDING'
                    and receipt.get('status') == part.upper() + '_REPLACED_ONLINE_VALIDATION_ROOT_PENDING',
                    'replacement receipt')
            if part == 'app':
                require(receipt.get('scope') == 'APP_ONLY_REPLACEMENT_NO_ONLINE_PASS'
                        and receipt.get('phase') == 'completed' and receipt.get('new_image_verified') is True
                        and receipt.get('stage_receipt_verified') is True, 'app replacement')
                observed['frontend_revision'] = receipt.get('frontend_revision')
            else:
                require(receipt.get('scope') == 'FRONTEND_ONLY_NO_BROWSER_PASS', 'frontend replacement')
                digest(receipt.get('journal_sha256'))
            observed[part] = deployed
            if not protected_only:
                proof = evidence.document(directory, item['verification_sha256'])
                require(set(proof) == {'host', 'component', 'receipt', 'verified_utc', 'result', 'report_sha256'}
                        and proof['host'] == host and proof['component'] == part and proof['receipt'] == item['receipt']
                        and proof['result'] == 'accepted' and deployed <= timestamp(proof['verified_utc']) <= finished,
                        'component verification')
                _report_text(evidence.document(directory, proof['report_sha256'], '.report'))
            directory_path = _release_dir(item['release_dir'], config)
            require(origins.setdefault(item['receipt'], directory_path) == directory_path,
                    'receipt release directory changed')
            dirs.append(directory_path)
            im = images.get(image, {})
            require(im.get('Id') == image and im.get('Config', {}).get('Labels', {}).get(REVISION) == source
                    and revisions.setdefault((part, source), image) == image
                    and source_trees.setdefault(source, tree) == tree, 'image revision or conflict')
            if check_live and not selected:
                current = live.get('/WeKnora-' + part, {})
                require(current.get('Id') == cid and current.get('Image') == image
                        and current.get('State', {}).get('Running') is True
                        and current['State'].get('Health', {}).get('Status', 'healthy') == 'healthy', 'live identity')
            pair[part], sources[part] = image, source
        key = tuple(pair[p] for p in PARTS)
        require(key not in seen and len(set(key)) == 2, 'duplicate/ambiguous component pair')
        seen.add(key)
        timeline.append({p: final['components'][p]['receipt'] for p in PARTS})
        observations.append(observed)
        if protected_only:
            _history_protection(final, config, evidence, directory, max(observed[p] for p in PARTS))
        group = dict(component_sources=sources, images=pair,
                     finished=max(observed[p] for p in PARTS) if protected_only else finished,
                     metadata=str(Path(directory) / (ref + '.json')))
        if protected_only:
            group['protection_only'] = True
        selected.append(group)
    require(accepted_count >= config['rollback_groups'] + 1, 'accepted component rollback depth')
    if one:
        journal = single_history(bundle, directory, records, evidence, timeline, selected, origins,
                                 revisions, source_trees, check_live)
        return selected, dirs, dict(bundle, journal=journal)
    for n, observation in enumerate(observations):
        expected = selected[n]['component_sources']['frontend']
        if observation['frontend'] > observation['app']:
            if n + 1 < len(selected):
                expected = selected[n + 1]['component_sources']['frontend']
            else:
                expected = images.get(bundle['legacy_current']['frontend'], {}).get('Config', {}).get('Labels', {}).get(REVISION)
        require(observation['frontend_revision'] == expected, 'frontend at app replacement')
    # Independently maintained by the deployment authority. The updater
    # cannot create this journal from a proposal or silently skip a release.
    journal = parse(evidence.read(private_directory(directory) / 'deployment-history.json'))
    require(set(journal) == {'host', 'legacy_current', 'receipts'}
            and journal['host'] == host and journal['legacy_current'] == bundle['legacy_current']
            and type(journal['receipts']) is list, 'deployment history identity')
    entries = journal['receipts']
    require((entries if check_live else entries[-len(timeline):]) == timeline,
            'deployment history incomplete')
    for newer_pair, older_pair in zip(timeline, timeline[1:]):
        require(sum(newer_pair[p] != older_pair[p] for p in PARTS) == 1,
                'missing intermediate component release')
    # Reconstruct each post-anchor event from the actual managed originals.
    # Never infer that an absent generation passed business acceptance.
    anchors = [g for g in bundle['legacy_groups'] if g['images'] == bundle['legacy_current']]
    require(len(anchors) == 1, 'ambiguous history anchor')
    anchor_time = anchors[0]['finished']
    expected = []
    for index, pair in enumerate(timeline):
        prior = selected[index+1]['images'] if index+1 < len(timeline) else bundle['legacy_current']
        changed = [p for p in PARTS if selected[index]['images'][p] != prior[p]]
        require(len(changed) == 1, 'missing transition from anchor')
        part = changed[0]
        if index+1 < len(timeline):
            require(pair[part] != timeline[index+1][part], 'event component mismatch')
        when = observations[index][part]
        require(when > anchor_time and (not expected or when < expected[-1][0])
                and observations[index][next(p for p in PARTS if p != part)] < when,
                'deployment event order')
        expected.append((when, pair[part]))
    actual, witnessed = [], set()
    for record in records:
        raw = record['data']
        if (raw.get('online_validation') != 'ROOT_PENDING'
                and not str(raw.get('status', '')).endswith('_REPLACED_ONLINE_VALIDATION_ROOT_PENDING')
                and not str(record.get('path', '')).endswith('replacement-result.json')):
            continue
        when = timestamp(raw.get('finished_utc'))
        if not check_live and when > expected[0][0]:
            continue  # The full proposed chain checks these newer events.
        path = canonical(record['path'])
        original = evidence.read(path, private=False)
        ref = sha256(original)
        if when <= anchor_time and ref not in origins:
            require((raw.get('status'), when) not in deployments, 'conflicting deployment event')
            continue
        require(ref in origins and origins[ref] == path.parent, 'unbound deployment receipt')
        require(path.name.endswith('replacement-result.json') and ref not in witnessed,
                'ambiguous deployment original')
        # Check root ownership, mode and single-link status on the actual
        # source as well as its content-addressed copy, including reused parts.
        require(evidence.read(path) == original, 'deployment original changed')
        witnessed.add(ref)
        if when > anchor_time:
            actual.append((when, ref))
    require(witnessed == set(origins) and sorted(actual, reverse=True) == expected,
            'deployment originals incomplete')
    for record in records:
        raw = record['data']
        source = raw.get('source_sha')
        if source and 'source_tree' in raw:
            tree = raw['source_tree']
            require(isinstance(tree, str) and re.fullmatch('[a-f0-9]{40}', tree)
                    and source_trees.setdefault(source, tree) == tree, 'scanned receipt tree conflict')
        for part in PARTS:
            image = revisions.get((part, raw.get('source_sha')))
            if image:
                # A native single-component receipt can share its source
                # revision with the other component without declaring it.
                other = 'frontend' if part == 'app' else 'app'
                if (raw.get('status') == other.upper() + '_REPLACED_ONLINE_VALIDATION_ROOT_PENDING'
                        and part not in raw and 'images' not in raw and 'runtime' not in raw
                        and 'frontend_runtime' not in raw):
                    continue
                declared = raw.get('images', {}).get(part)
                runtime = raw.get('runtime', {}).get(part, {}).get('image')
                native = raw.get(part, {}).get('image')
                values = [x for x in (declared, runtime, native) if x is not None]
                # Paired-format records use flat runtime and frontend_runtime.
                flat = raw.get('runtime' if part == 'app' else 'frontend_runtime', {}).get('image')
                if flat is not None:
                    values.append(flat)
                require(values and all(x == image for x in values), 'scanned receipt conflict')
    dirs.extend(_release_dir(p, config) for p in bundle['legacy_dirs'])
    return selected, dirs, bundle


def check_transition(old, new, old_bundle=None, new_bundle=None):
    """Only add a pin/protections, or prepend releases; no other config drift."""
    if single(new):
        require(new_bundle and new_bundle['format'] == SINGLE, 'single bundle required')
        mutable = {'retention_policy', 'rollback_groups', 'derived_pair_bundle', 'component_release_sha256',
                   'extra_protected_paths', 'extra_protected_images'}
        if 'component_release_directory' not in old:
            mutable.add('component_release_directory')
        require({k: v for k, v in old.items() if k not in mutable} ==
                {k: v for k, v in new.items() if k not in mutable}, 'unrelated config changed')
        if single(old):
            prior = old_bundle['journal']['events']
            events = new_bundle['journal']['events']
            require(events == prior or (events[1:] == prior and
                    new_bundle['releases'][1] == old_bundle['releases'][0]), 'last verified backup lost')
            require(new_bundle['db_identity_sha256'] == old_bundle['db_identity_sha256'], 'database identity')
        return
    require(not single(old), 'single policy downgrade')
    mutable = {'component_release_sha256', 'extra_protected_paths', 'extra_protected_images'}
    if 'component_release_directory' not in old:
        mutable.add('component_release_directory')
    for key in old.keys() | new.keys():
        if key not in mutable:
            require(key in old and key in new and old[key] == new[key], 'unrelated config changed: ' + key)
    for key, values in protections(old).items():
        require(set(values).issubset(protections(new)[key]), 'protection set shrank')
    require('component_release_sha256' in new and new_bundle is not None, 'new component chain required')
    if old_bundle is not None:
        require(new_bundle['legacy_pin'] == old_bundle['legacy_pin']
                and new_bundle['legacy_current'] == old_bundle['legacy_current'], 'legacy anchor changed')
        if old_bundle.get('format') == 'component-chain-v3':
            require(new_bundle.get('format') == 'component-chain-v3', 'component chain format downgrade')
        previous = old_bundle['releases']
        require(new_bundle['releases'][-len(previous):] == previous, 'history must only prepend')
        for key in ('legacy_groups', 'legacy_dirs'):
            require(all(value in new_bundle[key] for value in old_bundle[key]), 'legacy protection shrank')


def update_config(path, expected_sha256, proposed_bytes, state_dir, validate):
    """CAS one existing private config after old/new admission under cleanup's lock.

    validate(old, new, evidence) must inspect the same fresh runtime snapshot,
    preserve the old effective selections, and return (old_bundle, new_bundle).
    It must not call cleanup execute/main or mutate deployment state.
    """
    digest(expected_sha256)
    with execution_lock(state_dir):
        path = canonical(path)
        private_directory(path.parent)
        evidence = Evidence()
        if isinstance(proposed_bytes, (str, Path)):
            proposed_bytes = evidence.read(proposed_bytes)
        require(type(proposed_bytes) is bytes and len(proposed_bytes) <= 256 * 1024,
                'invalid proposal bytes')
        proposed = parse(proposed_bytes)
        original = evidence.read(path)
        require(sha256(original) == expected_sha256, 'config CAS mismatch')
        old = parse(original)
        old_bundle, new_bundle = validate(old, proposed, evidence)
        check_transition(old, proposed, old_bundle, new_bundle)
        if single(proposed):
            require(new_bundle['delta']['base_sha256'] == expected_sha256, 'reviewed config digest')
        evidence.unchanged()
        require(evidence.read(path) == original, 'config CAS changed')
        temporary = path.with_name('.' + path.name + '.' + uuid.uuid4().hex + '.tmp')
        fd = os.open(str(temporary), os.O_WRONLY | os.O_CREAT | os.O_EXCL | getattr(os, 'O_NOFOLLOW', 0), 0o600)
        try:
            with os.fdopen(fd, 'wb') as stream:
                stream.write(proposed_bytes)
                stream.flush()
                os.fsync(fd)
            # Recheck after writing the candidate; original evidence is never changed.
            require(validate(old, proposed, evidence) == (old_bundle, new_bundle),
                    'final admission changed')
            evidence.unchanged()
            require(evidence.read(path) == original, 'config CAS changed')
            os.replace(temporary, path)
            if os.name == 'posix':
                directory_fd = os.open(str(path.parent), os.O_RDONLY | os.O_DIRECTORY)
                try:
                    os.fsync(directory_fd)
                finally:
                    os.close(directory_fd)
        finally:
            if temporary.exists():
                temporary.unlink()  # This process's exclusive temporary config only.
    return sha256(proposed_bytes)
