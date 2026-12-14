#!/usr/bin/env python3
"""Bounded production retention; dry-run by default, no volumes or recursive rm."""
import argparse
import datetime as dt
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import time
import urllib.request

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
    return json.loads(path.read_text())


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


def choose_groups(records, images, current, rollback_count):
    """Only complete, verified successful production pairs qualify as rollback."""
    groups = {}
    for record in records:
        raw = record['data']
        sha = raw.get('source_sha', '')
        if raw.get('passed') is not True or raw.get('automatic_rollback') or not re.fullmatch('[a-f0-9]{40}', sha):
            continue
        runtime = raw.get('runtime', {})
        pair = {c: runtime.get(c, {}).get('image') for c in ('app', 'frontend')}
        if 'images' in raw:
            declared = raw['images']
            if not isinstance(declared, dict):
                continue
            declared_pair = {c: declared.get(c) for c in ('app', 'frontend')}
            if any(pair.values()) and pair != declared_pair:
                continue
            pair = declared_pair
        if not all(isinstance(i, str) and i in images and images[i]['Config'].get('Labels', {}).get(REVISION) == sha for i in pair.values()):
            continue
        finished = raw.get('finished')
        if not isinstance(finished, (int, float)) or finished <= 0:
            continue
        candidate = {'source_sha': sha, 'finished': finished, 'images': pair, 'metadata': record['path']}
        if sha not in groups or groups[sha]['finished'] < finished:
            groups[sha] = candidate
    live = [g for g in groups.values() if g['images'] == current]
    if len(live) != 1:
        raise ValueError('current healthy pair lacks an unambiguous successful deploy-status receipt')
    previous = sorted((g for g in groups.values() if g['source_sha'] != live[0]['source_sha']), key=lambda g: g['finished'], reverse=True)
    if len(previous) < rollback_count:
        raise ValueError('fewer than two complete available rollback pairs; preserve everything')
    return [live[0]] + previous[:rollback_count], list(groups.values())


def identity(containers):
    return {c['Id']: (c['Image'], c['State']['Running']) for c in containers}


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


def walk_managed(config, mounts, receipts_only=False):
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
                    if not receipts_only or name == 'deploy-status.json':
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
    with path.open('rb') as f:
        head = f.read(65536)
    if not (head.startswith((b'PGDMP', b'\x1f\x8b', b'PK\x03\x04', b'-- PostgreSQL', bytes.fromhex('fd377a585a00'), bytes.fromhex('28b52ffd'))) or head[257:262] == b'ustar'):
        return None
    return {'path': str(path), 'device': st.st_dev, 'inode': st.st_ino, 'bytes': st.st_size, 'allocated_bytes': getattr(st, 'st_blocks', (st.st_size + 511) // 512) * 512, 'mtime_ns': st.st_mtime_ns, 'ctime_ns': st.st_ctime_ns, 'head_sha256': hashlib.sha256(head).hexdigest()}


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


def execute(config, state_dir, apply=False):
    before = docker_containers()
    healthy(config, before)
    images = docker_images()
    by_name = {c['Name']: c for c in before}
    current = {c: by_name['/WeKnora-' + c]['Image'] for c in ('app', 'frontend')}
    mounts = [Path(m['Source']).resolve() for c in before for m in c['Mounts']]
    open_inodes, arguments = process_usage()
    files = list(walk_managed(config, mounts))
    records = [{'path': str(p), 'data': load_json(p)} for p in walk_managed(config, mounts, True) if p.name == 'deploy-status.json']
    selected, all_groups = choose_groups(records, images, current, config['rollback_groups'])
    component_state = Path(state_dir) / 'component-history.json'
    component_history = load_json(component_state) if component_state.exists() else config['initial_component_history']
    other_current = {c: by_name['/WeKnora-' + c]['Image'] for c in ('docreader', 'mcp')}
    components, component_retired, updated_components = component_retention(other_current, component_history, images, config['rollback_groups'])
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
    protected_dirs = [Path(g['metadata']).parent for g in selected]
    shas = [g['source_sha'] for g in selected]
    shas.extend(images[i]['Config'].get('Labels', {}).get(REVISION, '') for ids in components.values() for i in ids)
    shas = [sha for sha in shas if re.fullmatch('[a-f0-9]{40}', sha)]
    now = time.time()
    archives = [row for p in files if (row := archive_candidate(p, config, now, protected_dirs, shas, mounts, open_inodes, arguments, references))]
    # Only retire images proven to belong to superseded successful production pairs.
    # Unknown builds, other components, infrastructure and configured sandbox images remain.
    retired = ({i for g in all_groups for i in g['images'].values()} | component_retired) - protected
    image_plan = []
    for ident in sorted(retired):
        created = dt.datetime.fromisoformat(images[ident]['Created'].replace('Z', '+00:00')).timestamp()
        if created < now - config['staging_grace_hours'] * 3600:
            image_plan.append({'id': ident, 'tags': images[ident].get('RepoTags') or []})
    if len(archives) > config['max_delete_files'] or sum(x['allocated_bytes'] for x in archives) > config['max_delete_archive_bytes'] or len(image_plan) > config['max_delete_images']:
        raise ValueError('deletion batch exceeds configured bounds; preserve everything')
    report = {'started': now, 'apply': apply, 'selected_groups': selected, 'other_component_images': components, 'protected_images': sorted(protected), 'archive_plan': archives, 'image_plan': image_plan, 'archives_deleted': [], 'images_removed': [], 'images_retained_by_docker': [], 'storage_before': storage(config)}
    history = Path(state_dir) / 'history'
    history.mkdir(mode=0o700, parents=True, exist_ok=True)
    target = history / (dt.datetime.now(dt.timezone.utc).strftime('%Y%m%dT%H%M%S.%fZ') + '.json')
    def save():
        atomic_json(target, report)
        atomic_json(Path(state_dir) / 'last-run.json', report)
    def unchanged():
        if identity(docker_containers()) != identity(before):
            raise ValueError('deployment/container state changed; stop cleanup')
        if any(Path(p).read_bytes() != data for p, data in configs.items()):
            raise ValueError('Compose file changed; stop cleanup')
    save()
    try:
        if apply:
            for row in archives:
                unchanged()
                inodes, args = process_usage()
                fresh = archive_candidate(row['path'], config, time.time(), protected_dirs, shas, mounts, inodes, args, references)
                if fresh != row:
                    raise ValueError('archive changed/opened since planning; preserve it')
                report['deleting_archive'] = row['path']
                save()
                Path(row['path']).unlink()
                report['archives_deleted'].append(row)
                report.pop('deleting_archive')
                save()
            for row in image_plan:
                unchanged()
                process_usage()
                im = json.loads(run('docker', 'image', 'inspect', row['id']))[0]
                if im['Id'] in protected or set(im.get('RepoTags') or []) != set(row['tags']):
                    raise ValueError('image identity or tags changed')
                report['removing_image'] = row['id']
                save()
                p = subprocess.run(['docker', 'image', 'rm', '--no-prune', *(row['tags'] or [row['id']])], capture_output=True, timeout=120)
                remaining = subprocess.run(['docker', 'image', 'inspect', row['id']], capture_output=True, timeout=30)
                if p.returncode == 0 and remaining.returncode == 0:
                    left = json.loads(remaining.stdout)[0]
                    if left['Id'] == row['id'] and not left.get('RepoTags'):
                        subprocess.run(['docker', 'image', 'rm', '--no-prune', row['id']], capture_output=True, timeout=120)
                        remaining = subprocess.run(['docker', 'image', 'inspect', row['id']], capture_output=True, timeout=30)
                report['images_removed' if remaining.returncode else 'images_retained_by_docker'].append(row['id'])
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


def main():
    import fcntl
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--config', default='/etc/knowhub/retention.json')
    parser.add_argument('--state-dir', default='/var/lib/knowhub-retention')
    parser.add_argument('--apply', action='store_true')
    args = parser.parse_args()
    os.umask(0o077)
    config = load_json(args.config)
    if config['rollback_groups'] != 2 or config['backup_days'] != 30:
        raise ValueError('expected two rollback pairs and30day retention')
    state = Path(args.state_dir)
    state.mkdir(mode=0o700, parents=True, exist_ok=True)
    if state.resolve() != state:
        raise ValueError('unsafe state directory')
    with (state / 'execution.lock').open('a+') as lease:
        fcntl.flock(lease, fcntl.LOCK_EX | fcntl.LOCK_NB)
        started = time.time()
        try:
            report = execute(config, state, args.apply)
        except Exception as error:
            last = load_json(state / 'last-run.json') if (state / 'last-run.json').exists() else {}
            if last.get('finished', 0) < started:
                failure = {'passed': False, 'apply': args.apply, 'phase': 'admission_failed', 'started': started, 'finished': time.time(), 'error_type': type(error).__name__, 'error': str(error)[:300]}
                history = state / 'history'
                history.mkdir(mode=0o700, parents=True, exist_ok=True)
                atomic_json(history / (dt.datetime.now(dt.timezone.utc).strftime('%Y%m%dT%H%M%S.%fZ') + '.json'), failure)
                atomic_json(state / 'last-run.json', failure)
            raise
    print(json.dumps({'passed': report['passed'], 'apply': args.apply, 'rollback_sources': [g['source_sha'] for g in report['selected_groups'][1:]], 'archive_candidates': len(report['archive_plan']), 'archives_deleted': len(report['archives_deleted']), 'image_candidates': len(report['image_plan']), 'images_removed': len(report['images_removed'])}))


if __name__ == '__main__':
    main()
