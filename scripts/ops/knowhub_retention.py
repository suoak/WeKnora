#!/usr/bin/env python3
"""Bounded production retention; dry-run by default, no volumes or recursive rm."""
import argparse
import datetime as dt
import hashlib
import json
import math
import os
from pathlib import Path
import re
import stat
import subprocess
import time
import urllib.request
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
import knowhub_retention_components as component_evidence

DAY = 86400
REVISION = 'org.opencontainers.image.revision'
ARCHIVE = re.compile(r'.*\.(?:dump|sql|bak|backup|zip|tar|tgz)(?:\.(?:gz|xz|zst))?(?:\.(?:part|partial))?$', re.I)
SKIP_DIRS = {'.git', 'node_modules', 'vendor', 'data', 'uploads', 'docker', 'containerd', 'postgres', 'pgdata', 'redis', 'neo4j', '__pycache__'}


def run(*args, timeout=60):
    p = subprocess.run(list(args), capture_output=True, timeout=timeout)
    if p.returncode:
        raise RuntimeError('command failed: ' + ' '.join(args[:3]))
    return p.stdout


def load_json(path):
    path = Path(path)
    if path.is_symlink() or path.stat().st_size > 2 * 1024**2:
        raise ValueError('unsafe metadata: ' + str(path))
    return component_evidence.parse(path.read_bytes())


def atomic_json(path, value):
    path = Path(path)
    temporary = path.with_name(path.name + '.tmp')
    if path.is_symlink() or temporary.is_symlink():
        raise ValueError('state symlink')
    with temporary.open('w') as f:
        json.dump(value, f, indent=2)
        f.flush()
        os.fsync(f.fileno())
    os.replace(temporary, path)


# These keys are exclusive to the paired release schema; legacy receipts also have production_changed.
PAIRED_RECEIPT_FIELDS = ('started_utc', 'finished_utc', 'frontend_runtime', 'pair', 'provenance')


def _utc_timestamp(value):
    if not isinstance(value, str) or not value.strip():
        return None
    text = value[:-1] + '+00:00' if value.endswith('Z') else value
    try:
        parsed = dt.datetime.fromisoformat(text)
        if parsed.tzinfo is None or parsed.utcoffset() is None:
            return None
        timestamp = parsed.timestamp()
    except (TypeError, ValueError, OverflowError):
        return None
    return timestamp if math.isfinite(timestamp) and timestamp > 0 else None


def _paired_images(receipt, sha):
    runtime = receipt.get('runtime')
    frontend = receipt.get('frontend_runtime')
    pair = receipt.get('pair')
    if not all(isinstance(value, dict) for value in (runtime, frontend, pair)):
        return None
    if 'app' in runtime or 'frontend' in runtime:
        return None
    app_image, frontend_image = runtime.get('image'), frontend.get('image')
    if not all(isinstance(image, str) and image for image in (app_image, frontend_image)):
        return None
    if frontend.get('source_revision') != sha:
        return None
    if pair.get('source_sha') != sha or pair.get('app_source_revision') != sha or pair.get('frontend_source_revision') != sha:
        return None
    if pair.get('frontend_static_verified') is not True:
        return None
    if pair.get('app_image') != app_image or pair.get('frontend_image') != frontend_image:
        return None
    return {'app': app_image, 'frontend': frontend_image}


def normalize_paired_receipt(raw):
    """Normalize the established paired production receipt; reject hybrids and incomplete records."""
    if not any(field in raw for field in PAIRED_RECEIPT_FIELDS):
        return None
    if 'finished' in raw or 'images' in raw:
        return None
    sha = raw.get('source_sha')
    if not isinstance(sha, str) or not re.fullmatch('[a-f0-9]{40}', sha):
        return None
    if raw.get('passed') is not True or raw.get('production_changed') is not True:
        return None
    if raw.get('automatic_rollback') not in (None, False):
        return None
    started, finished = _utc_timestamp(raw.get('started_utc')), _utc_timestamp(raw.get('finished_utc'))
    if started is None or finished is None or finished < started:
        return None
    images = _paired_images(raw, sha)
    provenance = raw.get('provenance')
    if images is None or not isinstance(provenance, dict):
        return None
    if provenance.get('candidate_sha') != sha or provenance.get('app_image') != images['app'] or provenance.get('frontend_image') != images['frontend']:
        return None
    main_hashes = set()
    def same_main(holder):
        if 'main_sha' not in holder:
            return True
        value = holder['main_sha']
        if not isinstance(value, str) or not re.fullmatch('[a-f0-9]{40}', value):
            return False
        main_hashes.add(value)
        return True
    for holder in (raw, raw['pair'], provenance):
        if not same_main(holder):
            return None
    fresh = raw.get('fresh_main_challenge')
    if fresh is not None:
        if not isinstance(fresh, dict) or fresh.get('source_sha') != sha or not same_main(fresh):
            return None
    supplemental = raw.get('supplemental_verification')
    if supplemental is not None:
        if not isinstance(supplemental, dict) or supplemental.get('passed') is not True or supplemental.get('source_sha') != sha:
            return None
        if _paired_images(supplemental, sha) != images or not same_main(supplemental):
            return None
    if len(main_hashes) > 1:
        return None
    return {'source_sha': sha, 'finished': finished, 'images': images}



def choose_groups(records, images, current, rollback_count, *, protection_only_pairs=(), migrating=False):
    """Only complete, verified successful production pairs qualify as rollback."""
    groups = {}
    for record in records:
        raw = record['data']
        paired = normalize_paired_receipt(raw)
        if paired is not None:
            sha, pair, finished = paired['source_sha'], paired['images'], paired['finished']
        elif any(field in raw for field in PAIRED_RECEIPT_FIELDS):
            continue
        else:
            sha = raw.get('source_sha', '')
            if raw.get('passed') is not True or raw.get('automatic_rollback') or not re.fullmatch('[a-f0-9]{40}', sha):
                continue
            runtime = raw.get('runtime', {})
            if not isinstance(runtime, dict):
                continue
            pair = {c: runtime.get(c, {}).get('image') for c in ('app', 'frontend')}
            if 'images' in raw:
                declared = raw['images']
                if not isinstance(declared, dict):
                    continue
                declared_pair = {c: declared.get(c) for c in ('app', 'frontend')}
                if any(pair.values()) and pair != declared_pair:
                    continue
                pair = declared_pair
            finished = raw.get('finished')
            if isinstance(finished, bool) or not isinstance(finished, (int, float)) or not math.isfinite(finished) or finished <= 0:
                continue
        if not all(isinstance(i, str) and i in images and images[i]['Config'].get('Labels', {}).get(REVISION) == sha for i in pair.values()):
            continue
        # Match both component images before source-based deduplication.
        component_evidence.require(tuple(pair[p] for p in component_evidence.PARTS) not in protection_only_pairs,
                                   'protection-only pair conflicts with legacy rollback evidence')
        candidate = {'source_sha': sha, 'finished': finished, 'images': pair, 'metadata': record['path']}
        if sha not in groups or groups[sha]['finished'] < finished:
            groups[sha] = candidate
    live = [g for g in groups.values() if g['images'] == current]
    if len(live) != 1:
        raise ValueError('current healthy pair lacks an unambiguous successful deploy-status receipt')
    previous = sorted((g for g in groups.values() if g['source_sha'] != live[0]['source_sha']), key=lambda g: g['finished'], reverse=True)
    if not migrating and len(previous) < rollback_count:
        raise ValueError('fewer than two complete available rollback pairs; preserve everything')
    return [live[0]] + previous[:rollback_count], list(groups.values())


def identity(containers):
    return {c['Id']: (c['Image'], c['State']['Running'],
                      json.dumps(c.get('Mounts', []), sort_keys=True)) for c in containers}


def mounted_paths(containers):
    return sorted({Path(m['Source']).resolve() for c in containers for m in c['Mounts']
                   if m.get('Source')})


def receipt_paths(config, mounts, *, mode):
    component_evidence.require(mode in ('legacy', 'bootstrap', 'component'), 'receipt scan mode')
    native = mode != 'legacy'
    return sorted(p for p in walk_managed(config, mounts, True, native)
                  if receipt_name(p.name, native) and not any(m == p or m in p.parents for m in mounts))


def receipt_name(name, native):
    return name == 'deploy-status.json' or (native and name.endswith('replacement-result.json'))


def observe_objects(evidence, paths):
    for path in paths:
        st = component_evidence.canonical(path).lstat()
        evidence.observe('protected object ' + str(path), (st.st_dev, st.st_ino, st.st_mode))



def component_retention(current, history, images, count):
    """Other components use observed healthy runtime history, never build dates."""
    selected, retired, updated = {}, set(), {}
    for component, ident in current.items():
        observed = list(dict.fromkeys([ident] + history.get(component, [])))
        available = [i for i in observed if i in images]
        selected[component] = available[:count + 1]
        retired.update(available[count + 1:])
        updated[component] = observed[:1000]
    return selected, retired, updated


def docker_containers():
    ids = run('docker', 'ps', '-aq', '--no-trunc').decode().split()
    return json.loads(run('docker', 'inspect', *ids)) if ids else []


def docker_images():
    result = {}
    for ident in sorted(set(run('docker', 'image', 'ls', '-aq', '--no-trunc').decode().split())):
        im = json.loads(run('docker', 'image', 'inspect', ident))[0]
        result[im['Id']] = im
    return result


def walk_managed(config, mounts, receipts_only=False, native=False):
    count = 0
    for base in map(Path, config['scan_roots']):
        if base.resolve() != base or not base.is_dir():
            raise ValueError('scan root changed')
        for top in sorted(base.iterdir()):
            if top.is_symlink() or not top.is_dir() or not top.name.startswith('knowhub-'):
                continue
            # Scan operational release/backup trees, never arbitrary checkouts.
            hints = config['managed_directory_hints'] + (config.get('receipt_directory_hints', []) if receipts_only else [])
            if not any(hint in top.name for hint in hints):
                continue
            for current, dirs, names in os.walk(top, followlinks=False, onerror=lambda e: (_ for _ in ()).throw(e)):
                parent = Path(current)
                if any(parent == m or m in parent.parents for m in mounts):
                    dirs[:] = []
                    continue
                depth = len(parent.relative_to(top).parts)
                dirs[:] = [d for d in dirs if d not in SKIP_DIRS and not d.startswith('.') and depth < config['max_depth'] and not (parent / d).is_symlink()]
                count += 1
                if count > config['max_scan_directories']:
                    raise ValueError('directory scan limit exceeded')
                for name in names:
                    if not receipts_only or receipt_name(name, native):
                        yield parent / name


def process_usage():
    inodes, arguments, ancestors, busy = set(), [], set(), []
    pid = os.getpid()
    while pid > 1 and pid not in ancestors:
        ancestors.add(pid)
        try:
            pid = int(Path('/proc', str(pid), 'stat').read_text().rsplit(')', 1)[1].split()[1])
        except (OSError, ValueError):
            break
    for proc in Path('/proc').iterdir():
        if not proc.name.isdigit():
            continue
        try:
            if int(proc.name) not in ancestors:
                arguments.append((proc / 'cmdline').read_bytes())
            for fd in (proc / 'fd').iterdir():
                try:
                    st = fd.stat()
                    inodes.add((st.st_dev, st.st_ino))
                    target = os.readlink(fd)
                    if int(proc.name) not in ancestors and Path(target).name in {'deployment.lock', '.resource-execution.lock'}:
                        busy.append(proc.name)
                except OSError:
                    pass
        except (FileNotFoundError, ProcessLookupError):
            pass
    if busy:
        raise ValueError('deployment/staging lease is open; defer retention')
    return inodes, arguments


def archive_candidate(path, config, now, protected_dirs, protected_shas, mounts, open_inodes, arguments, references):
    path = Path(path)
    if not ARCHIVE.fullmatch(path.name) or path.is_symlink() or path.resolve() != path:
        return None
    if any(path == p or p in path.parents for p in protected_dirs + mounts):
        return None
    if any(sha[:9] in str(path) for sha in protected_shas):
        return None
    st = path.stat()
    if not stat.S_ISREG(st.st_mode) or st.st_nlink != 1 or st.st_mtime >= now - config['backup_days'] * DAY or st.st_ctime >= now - config['staging_grace_hours'] * 3600:
        return None
    if (st.st_dev, st.st_ino) in open_inodes or any(str(path).encode() in a for a in arguments) or any(str(path) in text for text in references):
        return None
    parent = path.parent.lstat()
    flags = os.O_RDONLY | getattr(os, 'O_NOFOLLOW', 0) | getattr(os, 'O_NONBLOCK', 0)
    with os.fdopen(os.open(path, flags | getattr(os, 'O_BINARY', 0)), 'rb') as f:
        if not os.path.samestat(st, os.fstat(f.fileno())):
            return None
        head = f.read(65536)
    if not (head.startswith((b'PGDMP', b'\x1f\x8b', b'PK\x03\x04', b'-- PostgreSQL', bytes.fromhex('fd377a585a00'), bytes.fromhex('28b52ffd'))) or head[257:262] == b'ustar'):
        return None
    return {'path': str(path), 'parent': [parent.st_dev, parent.st_ino], 'device': st.st_dev, 'inode': st.st_ino, 'bytes': st.st_size, 'allocated_bytes': getattr(st, 'st_blocks', (st.st_size + 511) // 512) * 512, 'mtime_ns': st.st_mtime_ns, 'ctime_ns': st.st_ctime_ns, 'head_sha256': hashlib.sha256(head).hexdigest()}


def unlink_archive(row):
    # All deployment/archive writers must participate in execution.lock.
    if os.name != 'posix' or not hasattr(os, 'O_NOFOLLOW') or os.unlink not in os.supports_dir_fd:
        raise ValueError('stable archive identity unavailable')
    path = Path(row['path'])
    parent = component_evidence.private_directory(path.parent)
    directory = os.open(parent, os.O_DIRECTORY | os.O_NOFOLLOW | os.O_RDONLY)
    try:
        base = os.fstat(directory)
        if ([base.st_dev, base.st_ino] != row['parent'] or not base.st_ino
                or not component_evidence.root_owned(base) or base.st_mode & 0o022):
            raise ValueError('archive parent replaced')
        fd = os.open(path.name, os.O_NOFOLLOW | os.O_NONBLOCK | os.O_RDONLY, dir_fd=directory)
        try:
            st = os.fstat(fd)
            if (not stat.S_ISREG(st.st_mode) or st.st_nlink != 1 or not st.st_ino
                    or not component_evidence.root_owned(st) or st.st_mode & 0o022
                    or (st.st_dev, st.st_ino, st.st_size, st.st_mtime_ns, st.st_ctime_ns) !=
                       tuple(row[k] for k in ('device', 'inode', 'bytes', 'mtime_ns', 'ctime_ns'))
                    or hashlib.sha256(os.read(fd, 65536)).hexdigest() != row['head_sha256']
                    or not os.path.samestat(base, parent.lstat())
                    or not os.path.samestat(st, os.stat(path.name, dir_fd=directory, follow_symlinks=False))):
                raise ValueError('archive identity changed')
            os.unlink(path.name, dir_fd=directory)
        finally:
            os.close(fd)
    finally:
        os.close(directory)


def retire_image(ident, protected):
    if ident in protected or not re.fullmatch('sha256:[0-9a-f]{64}', ident):
        raise ValueError('unverified image identity')
    current, = json.loads(run('docker', 'image', 'inspect', ident))
    if current['Id'] != ident or current['RepoTags'] not in (None, []):
        raise ValueError('image identity or tags changed')
    run('docker', 'image', 'rm', '--no-prune', ident, timeout=120)
    # A successful list is required. A failed inspect cannot prove absence.
    ids = run('docker', 'image', 'ls', '-aq', '--no-trunc').decode().split()
    if any(not re.fullmatch('sha256:[0-9a-f]{64}', item) for item in ids):
        raise ValueError('invalid image inventory')
    return ident not in ids


def storage(config):
    return [{'path': p, 'free_bytes': os.statvfs(p).f_bavail * os.statvfs(p).f_frsize} for p in config['scan_roots']]


def healthy(config, containers):
    by_name = {c['Name']: c for c in containers}
    for name in config['required_containers']:
        c = by_name['/' + name]
        if not c['State']['Running'] or c['State'].get('Health', {}).get('Status', 'healthy') != 'healthy':
            raise ValueError('required service not healthy: ' + name)
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    with opener.open(config['health_url'], timeout=10) as response:
        if response.status != 200:
            raise ValueError('frontend health failed')


def _extra_protected_paths(config):
    """Validated exact absolute protected paths from optional config.extra_protected_paths.
    Default [] compatible. Each entry must be canonical inside a configured scan root, no symlink/prefix tricks."""
    raw = config.get('extra_protected_paths', [])
    if not isinstance(raw, list):
        raise ValueError('extra_protected_paths must be list')
    roots = [Path(r) for r in config['scan_roots']] if raw else []
    out = []
    for value in raw:
        if not isinstance(value, str) or not value or '\x00' in value or '..' in Path(value).parts:
            raise ValueError('extra_protected_paths entry invalid')
        p = Path(value)
        if not p.is_absolute(): raise ValueError('extra_protected_paths entry not absolute')
        try:
            st = os.lstat(str(p))
        except OSError:
            raise ValueError('extra_protected_paths target missing')
        if stat.S_ISLNK(st.st_mode): raise ValueError('extra_protected_paths symlink refused')
        rp = Path(os.path.realpath(str(p)))
        if str(rp) != value: raise ValueError('extra_protected_paths non-canonical path')
        if not any(p == r or r in p.parents for r in roots):
            raise ValueError('extra_protected_paths outside scan roots')
        out.append(p)
    return out


def accepted_derived_record(config, current, images, records, *, historical=False, evidence=None):
    """Installation adapter seam. Site-specific fixed acceptance never ships here.

    A site with an existing derived pin must retain its independently reviewed
    exact validator as a separate installation delta. Refuse without it.
    """
    if 'derived_pair_bundle' in config:
        raise ValueError('derived acceptance adapter required; preserve existing site validator')
    return None, [], {}


def reviewed_delta(old, new, previous, proposed, containers):
    """Compare the effective protections, not just the two config lists."""
    ce = component_evidence
    old_groups, new_groups = previous[0], proposed[0]
    bundle = proposed[4]
    def dirs(selection):
        return set(selection[2]) | {Path(g['metadata']).parent for g in selection[0]
                                    if Path(g['metadata']).is_absolute() and 'component_sources' not in g}
    def ids(groups):
        return {i for group in groups for i in group['images'].values()}
    dropped_dirs = dirs(previous) - dirs(proposed)
    dropped_images = ids(old_groups) - ids(new_groups)
    removed = {k: sorted(set(v) - set(ce.protections(new)[k])) for k, v in ce.protections(old).items()}
    delta = bundle['delta']
    ce.require(delta == dict(base_sha256=ce.digest(delta['base_sha256']),
                             derived_pin=old.get('derived_pair_bundle', {}).get('sha256'),
                             component_pin=old.get('component_release_sha256'),
                             removed_dirs=sorted(map(str, dropped_dirs)), removed_images=sorted(dropped_images),
                             **removed), 'unreviewed retirement delta')
    # Only exact retired release directories and dedicated images may leave an
    # explicit history list. Files, unrelated roots and dependencies stay pinned.
    refs = {c['Image'] for c in containers}
    ce.require(set(removed['extra_protected_paths']) <= set(map(str, dropped_dirs))
               and set(removed['extra_protected_images']) <= dropped_images - refs,
               'independent protection cannot shrink')
    if previous[4] and previous[4]['format'] != ce.SINGLE:
        old_pairs = [{p: f['components'][p]['receipt'] for p in ce.PARTS}
                     for f in previous[4]['old_finals']]
        ce.require(bundle['journal']['events'][-len(old_pairs)-1:-1] == old_pairs, 'previous timeline lost')
    if old.get('derived_pair_bundle'):
        anchor = bundle['journal']['events'][-1]
        ce.require(all(anchor[p] == previous[3][key] for p, key in
                       [('app', 'app_receipt_sha256'), ('frontend', 'frontend_receipt_sha256')]), 'old anchor changed')


def single_retirement(bundle, records, selected, images):
    """Bound eligibility to named, reviewed objects from superseded events."""
    ce = component_evidence
    inventory = bundle['journal']['inventory']
    by_ref = {inventory[r['path']]: r for r in records}
    older = bundle['journal']['events'][2:]
    sources = {}
    parents = set()
    for event in older:
        for part in ce.PARTS:
            record = by_ref[event[part]]
            raw = record['data']
            sources[raw[part]['image']] = raw['source_sha']
            parents.add(Path(record['path']).parent)
    kept = {i for g in selected for i in g['images'].values()}
    retired = bundle['retire_images']
    ce.require(type(retired) is list and len(retired) == len(set(retired))
               and set(retired) <= sources.keys() - kept, 'invalid retired image scope')
    for image in retired:
        if image in images:
            ce.require(images[image]['Id'] == image and
                       images[image]['Config']['Labels'][REVISION] == sources[image], 'retired image changed')
    files = bundle['archive_files']
    ce.require(type(files) is dict, 'archive review')
    for path, identity in files.items():
        p = Path(path)
        ce.require(str(p) == path and p.is_absolute() and '..' not in p.parts
                   and set(p.parents) & parents and ARCHIVE.fullmatch(p.name)
                   and re.search(r'\.(zip|tar|tgz)(\.(gz|xz|zst))?$', p.name, re.I)
                   and type(identity) is dict and identity.get('path') == path, 'archive scope')
    return set(retired) & images.keys()



def release_selection(config, by_name, images, current, records, evidence, *, historical=False, migrating=False):
    one = component_evidence.single(config)
    mixed = 'component_release_sha256' in config
    chain, chain_dirs, bundle = component_evidence.component_chain(
        config, by_name, images, records, evidence, check_live=not historical) if mixed else ([], [], None)
    if one:
        # Legacy inputs still participate in the inventory and conflict checks.
        # A failed or early flat receipt is never promoted to a successful pair.
        for record in records:
            if Path(record['path']).name != 'deploy-status.json':
                continue
            raw = record['data']
            early = ('source_sha' not in raw and 'main_sha' in raw and 'finished' in raw
                     and 'image' in raw and 'frontend_image' in raw)
            source = raw.get('source_sha')
            identifiable = isinstance(source, str) and re.fullmatch('[a-f0-9]{40}', source)
            incomplete = ('error' in raw and raw.get('passed') is not True)
            flat = ('finished' in raw and ('images' in raw or 'runtime' in raw))
            partial = ('started_utc' in raw and 'pair' not in raw and
                       ('runtime' in raw or raw.get('passed') is False))
            component_evidence.require(early or identifiable and
                (incomplete or flat or partial or normalize_paired_receipt(raw) is not None),
                'unrecognized legacy record')
        observe_objects(evidence, chain_dirs)
        if not historical:
            single_retirement(bundle, records, chain, images)
        return chain, [], chain_dirs, {}, bundle
    # Preserve the historical selector/adapter input contract. Native
    # replacement outputs are already checked against the component timeline.
    records = [r for r in records if not r['path'].endswith('replacement-result.json')]
    derived, derived_dirs, report = accepted_derived_record(
        config, current, images, records, historical=mixed or historical, evidence=evidence)
    if derived is not None:
        records = records + [derived]
    anchor = bundle['legacy_current'] if mixed else (derived['data']['images'] if historical and derived else current)
    if mixed and 'derived_pair_bundle' in config:
        component_evidence.require(derived is not None and anchor == derived['data']['images'], 'historical anchor')
    protection_only_pairs = {tuple(g['images'][part] for part in component_evidence.PARTS)
                             for g in chain if g.get('protection_only')}
    selected, all_groups = choose_groups(records, images, anchor, config['rollback_groups'],
                                         protection_only_pairs=protection_only_pairs, migrating=migrating)
    if mixed:
        # Frozen original selections remain protected even if newer legacy
        # records would otherwise displace one under the old time ordering.
        pinned = bundle['legacy_groups']
        component_evidence.require(all(g in all_groups for g in pinned)
                                   and all(g in pinned for g in selected), 'legacy chain changed or incomplete')
        anchor_time = selected[0]['finished']
        component_evidence.require(all(g in pinned for g in all_groups if g['finished'] >= anchor_time),
                                   'unprotected release since legacy anchor')
        for group in pinned:
            for record in records:
                raw = record['data']
                if raw.get('source_sha') != group['source_sha']:
                    continue
                paired = normalize_paired_receipt(raw)
                declared = paired['images'] if paired else raw.get('images', {})
                runtime = raw.get('runtime', {})
                for part in ('app', 'frontend'):
                    values = [v for v in (declared.get(part), runtime.get(part, {}).get('image')) if v is not None]
                    component_evidence.require(values and all(v == group['images'][part] for v in values),
                                               'legacy receipt conflict')
        component_evidence.require(all(str(d) in bundle['legacy_dirs'] for d in derived_dirs),
                                   'historical directories missing')
        selected = chain + pinned
    observe_objects(evidence, chain_dirs + derived_dirs +
                    [Path(g['metadata']).parent for g in selected if Path(g['metadata']).is_absolute()])
    return selected, all_groups, chain_dirs + derived_dirs, report, bundle


def validate_update(old, new, evidence):
    """Read runtime/evidence only; never run cleanup as part of an update."""
    component_evidence.require((component_evidence.single(old) or old.get('rollback_groups') == 2) and old.get('backup_days') == 30,
                               'existing retention policy')
    evidence.read(__file__, private=False)
    evidence.read(component_evidence.__file__, private=False)
    process_usage()
    before = docker_containers()
    healthy(old, before)
    mounts = mounted_paths(before)
    initial_identity = identity(before)
    evidence.observe('container inventory', initial_identity)
    images = docker_images()
    evidence.observe('image inventory', images)
    for config in (old, new):
        component_evidence.require(all(i in images for i in config.get('extra_protected_images', [])),
                                   'extra protected image missing')
    by_name = {c['Name']: c for c in before}
    current = {c: by_name['/WeKnora-' + c]['Image'] for c in ('app', 'frontend')}
    def observe_paths(config, historical):
        extras = _extra_protected_paths(config)
        evidence.observe('old paths' if historical else 'new paths',
                         [(str(p), st.st_dev, st.st_ino, st.st_mode)
                          for p in extras for st in (p.lstat(),)])

    # Bootstrap must see native originals on both sides of the CAS.
    component_evidence.require('component_release_sha256' in new, 'new component chain required')
    mode = 'component' if 'component_release_sha256' in old else 'bootstrap'

    def select(config, historical):
        paths = receipt_paths(config, mounts, mode=mode)
        evidence.observe('receipt inventory', sorted(map(str, paths)))
        records = [{'path': str(p), 'data': component_evidence.parse(evidence.read(p, private=False))} for p in paths]
        observe_paths(config, historical)
        result = release_selection(config, by_name, images, current, records, evidence, historical=historical,
                                   migrating=historical and component_evidence.single(new) and
                                   'component_release_sha256' not in old)
        if result[4]:
            component_evidence.require(not any(m == p or m in p.parents for p in result[2] for m in mounts),
                                       'mounted release directory')
        return result
    previous = select(old, True)
    proposed = select(new, False)
    if component_evidence.single(new):
        if previous[4] and not component_evidence.single(old):
            previous[4]['old_finals'] = [evidence.document(old.get('component_release_directory',
                '/etc/knowhub/component-releases'), ref) for ref in previous[4]['releases']]
        reviewed_delta(old, new, previous, proposed, before)
        evidence.observe('container configs', {c['Id']: c['Config'] for c in before})
        evidence.observe('mount sources', list(map(str, mounts)))
        evidence.observe('mount sources', list(map(str, mounted_paths(docker_containers()))))
    else:
        component_evidence.require(all(g in proposed[0] for g in previous[0])
                                   and set(previous[2]).issubset(proposed[2]), 'effective history protection shrank')
    component_evidence.require(identity(docker_containers()) == initial_identity, 'deployment changed during update')
    process_usage()
    evidence.observe('image inventory', docker_images())
    evidence.observe('receipt inventory', list(map(str, receipt_paths(new, mounts, mode=mode))))
    observe_paths(old, True)
    observe_paths(new, False)
    evidence.unchanged()
    return previous[4], proposed[4]


def execute(config_path, state_dir, apply=False):
    """Accept only a path. The cleanup body is private to this locked entry."""
    state = Path(state_dir)

    def _execute(config, state_dir, apply, *, evidence):
        before = docker_containers()
        healthy(config, before)
        images = docker_images()
        by_name = {c['Name']: c for c in before}
        current = {c: by_name['/WeKnora-' + c]['Image'] for c in ('app', 'frontend')}
        mounts = mounted_paths(before)
        initial_identity = identity(before)
        open_inodes, arguments = process_usage()
        files = list(walk_managed(config, mounts))
        mode = 'component' if 'component_release_sha256' in config else 'legacy'
        scanned = receipt_paths(config, mounts, mode=mode)
        records = [{'path': str(p), 'data': component_evidence.parse(evidence.read(p, private=False))} for p in scanned]
        selected, all_groups, accepted_dirs, acceptance_report, bundle = release_selection(
            config, by_name, images, current, records, evidence)
        if bundle:
            component_evidence.require(not any(m == p or m in p.parents for p in accepted_dirs for m in mounts),
                                       'mounted release directory')
        component_state = Path(state_dir) / 'component-history.json'
        component_history = load_json(component_state) if component_state.exists() else config['initial_component_history']
        other_current = {c: by_name['/WeKnora-' + c]['Image'] for c in ('docreader', 'mcp')}
        components, component_retired, updated_components = component_retention(other_current, component_history, images, 2)
        protected = {c['Image'] for c in before} | set(config['extra_protected_images'])
        protected.update(i for group in selected for i in group['images'].values())
        protected.update(i for ids in components.values() for i in ids)
        for ident in protected:
            if ident not in images:
                raise ValueError('protected image missing: ' + ident)
        volumes = run('docker', 'volume', 'ls', '-q').decode().split()
        configs = {}
        for c in before:
            for path in c['Config'].get('Labels', {}).get('com.docker.compose.project.config_files', '').split(','):
                if path and Path(path).is_file():
                    configs[path] = Path(path).read_bytes()
        references = [raw.decode(errors='replace') for raw in configs.values()] + [json.dumps(c['Config']) for c in before]
        extra_protected = _extra_protected_paths(config)
        observe_objects(evidence, extra_protected)
        protected_dirs = [Path(g['metadata']).parent for g in selected] + accepted_dirs + extra_protected
        shas = [g['source_sha'] for g in selected if 'source_sha' in g]
        shas.extend(s for g in selected for s in g.get('component_sources', {}).values())
        shas.extend(images[i]['Config'].get('Labels', {}).get(REVISION, '') for ids in components.values() for i in ids)
        shas = [sha for sha in shas if re.fullmatch('[a-f0-9]{40}', sha)]
        now = time.time()
        evidence.unchanged()
        one = component_evidence.single(config)
        if one:
            # Single mode never extends archive deletion to database exports.
            files = [p for p in files if str(p) in bundle['archive_files']]
        archives = [row for p in files if (row := archive_candidate(p, config, now, protected_dirs, shas, mounts, open_inodes, arguments, references))]
        # Only retire images proven to belong to superseded successful production pairs.
        # Unknown builds, other components, infrastructure and configured sandbox images remain.
        retired = ({i for g in all_groups for i in g['images'].values()} | component_retired) - protected
        if one:
            component_evidence.require(all(row == bundle['archive_files'][row['path']] for row in archives),
                                       'reviewed archive changed')
            retired = single_retirement(bundle, records, selected, images) - protected
            # Leave shared dependency history and Compose references untouched.
            retired = {i for i in retired if not any(i in text or i[7:] in text for text in references)}
        image_plan = []
        for ident in sorted(retired):
            if 'RepoTags' not in images[ident] or images[ident]['RepoTags'] not in (None, []):
                continue
            created = dt.datetime.fromisoformat(images[ident]['Created'].replace('Z', '+00:00')).timestamp()
            if created < now - max(config['staging_grace_hours'] * 3600, 30 * DAY if one else 0):
                image_plan.append({'id': ident, 'tags': images[ident].get('RepoTags') or []})
        if len(archives) > config['max_delete_files'] or sum(x['allocated_bytes'] for x in archives) > config['max_delete_archive_bytes'] or len(image_plan) > config['max_delete_images']:
            raise ValueError('deletion batch exceeds configured bounds; preserve everything')
        report = {'started': now, 'apply': apply, 'selected_groups': selected, 'other_component_images': components, 'protected_images': sorted(protected), 'archive_plan': archives, 'image_plan': image_plan, 'archives_deleted': [], 'images_removed': [], 'images_retained_by_docker': [], 'storage_before': storage(config)}
        if bundle:
            report['component_release_sha256'] = config['component_release_sha256']
            if one:
                report['historical_backups'] = selected[1:]
                report['selected_groups'] = selected[:1]
                report['same_database_rollback_authorized'] = False
            if bundle['format'] == 'component-chain-v3':
                report['selected_groups'] = [g for g in selected if not g.get('protection_only')]
                report['historical_protection_groups'] = [g for g in selected if g.get('protection_only')]
        if acceptance_report:
            report['derived_pair_index'] = acceptance_report
        history = Path(state_dir) / 'history'
        history.mkdir(mode=0o700, parents=True, exist_ok=True)
        target = history / (dt.datetime.now(dt.timezone.utc).strftime('%Y%m%dT%H%M%S.%fZ') + '.json')
        def save():
            atomic_json(target, report)
            atomic_json(Path(state_dir) / 'last-run.json', report)
        def unchanged():
            evidence.unchanged()
            observe_objects(evidence, _extra_protected_paths(config))
            actual = docker_containers()
            if one:
                component_evidence.require(mounted_paths(actual) == mounts and
                    {c['Id']: c['Config'] for c in actual} == {c['Id']: c['Config'] for c in before},
                    'mount or configuration drift')
                component_evidence.require(run('docker', 'volume', 'ls', '-q').decode().split() == volumes,
                                           'volume inventory changed')
                healthy(config, actual)
            if identity(actual) != initial_identity:
                raise ValueError('deployment/container state changed; stop cleanup')
            component_evidence.require(receipt_paths(config, mounts, mode=mode) == scanned, 'scanned receipt inventory changed')
            if bundle:
                latest = docker_images()
                if one:
                    component_evidence.require(all(i in latest for i in protected), 'protected dependency lost')
                fresh = release_selection(config, {c['Name']: c for c in actual}, latest, current, records, evidence)
                component_evidence.require(fresh[0] == selected and fresh[2] == accepted_dirs, 'release selection changed')
            if any(Path(p).read_bytes() != data for p, data in configs.items()):
                raise ValueError('Compose file changed; stop cleanup')
        save()
        try:
            if apply:
                for row in archives:
                    report['deleting_archive'] = row['path']
                    save()
                    unchanged()
                    inodes, args = process_usage()
                    fresh = archive_candidate(row['path'], config, time.time(), protected_dirs, shas, mounts, inodes, args, references)
                    if fresh is None or fresh != row or any(Path(row['path']) == p or p in Path(row['path']).parents for p in extra_protected):
                        raise ValueError('archive changed/opened since planning; preserve it')
                    unlink_archive(row)
                    report['archives_deleted'].append(row)
                    report.pop('deleting_archive')
                    save()
                for row in image_plan:
                    report['removing_image'] = row['id']
                    save()
                    unchanged()
                    process_usage()
                    if one:
                        component_evidence.require(docker_images().get(row['id']) == images[row['id']],
                                                   'retirement image changed')
                    removed = retire_image(row['id'], protected)
                    report['images_removed' if removed else 'images_retained_by_docker'].append(row['id'])
                    report.pop('removing_image')
                    save()
            unchanged()
            if run('docker', 'volume', 'ls', '-q').decode().split() != volumes:
                raise ValueError('volume inventory changed')
            for ident in protected:
                if json.loads(run('docker', 'image', 'inspect', ident))[0]['Id'] != ident:
                    raise ValueError('protected image changed')
            healthy(config, docker_containers())
            if apply:
                atomic_json(component_state, updated_components)
            report.update(passed=True, containers_and_configs_unchanged=True, volumes_retained=True)
        except Exception as error:
            report.update(passed=False, error_type=type(error).__name__, error=str(error)[:300])
            raise
        finally:
            report.update(finished=time.time(), storage_after=storage(config))
            save()
        return report


    with component_evidence.execution_lock(state):
        # Load inside the lock: an updater cannot replace the config between
        # loading it and acquiring the cleanup lease.
        started = time.time()
        try:
            evidence = component_evidence.Evidence()
            evidence.read(__file__, private=False)
            evidence.read(component_evidence.__file__, private=False)
            config = component_evidence.parse(evidence.read(config_path))
            if not component_evidence.single(config) and (config['rollback_groups'] != 2 or config['backup_days'] != 30):
                raise ValueError('expected two rollback pairs and30day retention')
            return _execute(config, state, apply, evidence=evidence)
        except Exception as error:
            # Always emit the first failure before attempting state writes.
            print(json.dumps({'phase': 'retention_failed', 'error_type': type(error).__name__,
                              'reason': str(error)[:300]}), file=sys.stderr, flush=True)
            last = load_json(state / 'last-run.json') if (state / 'last-run.json').exists() else {}
            if last.get('finished', 0) < started:
                failure = {'passed': False, 'apply': apply, 'phase': 'admission_failed', 'started': started, 'finished': time.time(), 'error_type': type(error).__name__, 'error': str(error)[:300]}
                history = state / 'history'
                history.mkdir(mode=0o700, parents=True, exist_ok=True)
                atomic_json(history / (dt.datetime.now(dt.timezone.utc).strftime('%Y%m%dT%H%M%S.%fZ') + '.json'), failure)
                atomic_json(state / 'last-run.json', failure)
            raise


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--config', default='/etc/knowhub/retention.json')
    parser.add_argument('--state-dir', default='/var/lib/knowhub-retention')
    parser.add_argument('--apply', action='store_true')
    parser.add_argument('--update-config', metavar='PROPOSED_JSON')
    parser.add_argument('--expected-config-sha256')
    args = parser.parse_args()
    os.umask(0o077)
    state = Path(args.state_dir)
    if args.update_config:
        if args.apply or not args.expected_config_sha256:
            parser.error('config update requires an expected config digest and excludes --apply')
        result = component_evidence.update_config(args.config, args.expected_config_sha256, args.update_config,
                                                  state, validate_update)
        print(json.dumps({'config_updated': True, 'sha256': result, 'cleanup_executed': False}))
        return
    if args.expected_config_sha256:
        parser.error('--expected-config-sha256 requires --update-config')
    report = execute(args.config, state, args.apply)
    print(json.dumps({'passed': report['passed'], 'apply': args.apply, 'historical_backups': len(report.get('historical_backups', [])), 'rollback_sources': [g.get('source_sha', g.get('component_sources')) for g in report['selected_groups'][1:]], 'archive_candidates': len(report['archive_plan']), 'archives_deleted': len(report['archives_deleted']), 'image_candidates': len(report['image_plan']), 'images_removed': len(report['images_removed'])}))


if __name__ == '__main__':
    main()
