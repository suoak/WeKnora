"""Read-only offline cross-check for app-only release packets. No imports from release code."""
import argparse, ast, hashlib, json, re, sys
from pathlib import Path

def need(condition, key):
    if not condition:
        raise ValueError(key)

def sha(raw):
    return hashlib.sha256(raw).hexdigest()

def unique(items):
    out = {}
    for key, value in items:
        need(key not in out, "duplicate_json_key")
        out[key] = value
    return out

def parse(raw):
    return json.loads(raw, object_pairs_hook=unique)

def const(code, key):
    values = [n.value for n in ast.parse(code).body if isinstance(n, ast.Assign)
              and any(isinstance(t, ast.Name) and t.id == key for t in n.targets)]
    need(len(values) == 1, "constant_" + key)
    return ast.literal_eval(values[0])

def roles(c, q, binding, digest):
    need(c['current_id'] != c['candidate_id'], 'same_container')
    for key in ['candidate_id', 'candidate_image', 'server_sha256']:
        need(c[key] == binding[key], 'receipt_' + key)
    for key in ['candidate_id', 'candidate_image']:
        need(q['request'][key] == c[key], 'request_' + key)
    for key, field in [('OLD','current_id'), ('NEW','candidate_id'),
                       ('BASE','current_image'), ('IMAGE','candidate_image')]:
        need(const(q['v3'],key) == c[field], 'reader_' + key)
    ref = parse(q['reference'])
    need(sha(q['reference'].encode()) == q['reference_sha'], 'reference_bytes')
    need(re.fullmatch('[a-f0-9]{64}', digest) and const(q['v3'],'EXPECTED') == digest
         and all(d['configuration_sha256'] == digest for d in
                 [q['request'],q['profile'],ref]), 'configuration')
    need(sha(q['v3'].encode()) == const(q['sources']['redis_inprocess_auth.py'],'V3_PIN'), 'nested_reader')

def audit(args):
    need(not args.entry.is_symlink(), "entry_symlink")
    root = args.entry.resolve(strict=True).parent
    def read(name):
        p = root / name
        need(p.name == name and not p.is_symlink() and p.resolve(strict=True) == p, 'path')
        return p.read_bytes()
    entry = read(args.entry.name)
    manifest = read(const(entry,'PINS'))
    need(sha(manifest) == args.manifest_sha, 'manifest_hash')
    pins = parse(manifest)
    need(pins[args.entry.name] == sha(entry), 'entry_hash')
    for name, expected in pins.items():
        need(sha(read(name)) == expected, 'file_hash')
    def one(pattern):
        names = [k for k in pins if re.fullmatch(pattern, k)]
        need(len(names) == 1, 'file_selection')
        return read(names[0])
    c = parse(one(r'replace.*-creation[.]json'))
    need(re.fullmatch('[0-9a-f]{40}', args.commit) and c['source_sha'] == args.commit, 'revision')
    binding = const(entry, 'EXPECTED_BINDING')
    need(binding == parse(one('replace.*-binding[.]json')), 'binding')
    need(sha(json.dumps(c, sort_keys=True, separators=(',',':')).encode()) == binding['creation_receipt_sha256'], 'creation_hash')
    base = one('minimal[0-9]+_root[.]py')
    need(sha(base) == const(entry, 'BASE_PIN'), 'base_bytes')
    queue = parse(one('reader.*-queue[.]json'))
    projection = parse(one('config-projection.*-result[.]json'))['observation']
    for flag in ['fixed_roles_match','states_unchanged','mount_metadata_equal','source_revision_matches']:
        need(projection[flag] is True, 'projection_' + flag)
    q = queue['queue_template']
    roles(c, q, binding, projection['configuration_sha256'])
    need(sha(queue['queue_code'].encode()) == queue['queue_pin'], 'bootstrap')
    need(const(queue['queue_code'],'PINS') == {name:sha(code.encode()) for name,code in q['sources'].items()}, 'loaded_sources')
    name = const(entry,'ONCE')
    need(isinstance(name, str) and re.fullmatch(r'[a-zA-Z0-9_-][a-zA-Z0-9_.-]*[.]once', name), 'marker_path')
    marker = root / name
    if args.history:
        need(marker.is_file(), 'missing_history')
    else:
        need(not marker.exists() and not marker.is_symlink(), 'attempt_already_used')
    return dict(mode='historical' if args.history else 'offline', checked_files=len(pins),
                revision=args.commit, static_checks='pass', live_state='not_checked',
                release_authorized=False)

if __name__ == '__main__':
    ap = argparse.ArgumentParser()
    ap.add_argument('entry', type=Path)
    ap.add_argument('manifest_sha')
    ap.add_argument('commit')
    ap.add_argument('--history', action='store_true')
    try:
        print(json.dumps(audit(ap.parse_args()),sort_keys=True))
    except Exception as exc:
        key = str(exc) if type(exc) is ValueError and re.fullmatch('[a-zA-Z_]{1,48}',str(exc)) else type(exc).__name__
        print(json.dumps(dict(static_checks='stop',reason=key)))
        sys.exit(1)
