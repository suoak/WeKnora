"""Controlled merge-source diagnostic provenance; no network or business writes."""
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys

SOURCE = '2177881b4e45baa7a81b56563fe616d85508cb24'
TREE = '20e51278ceef55df35b8e9dfb17ce357dd5a23cb'
RUNNER_CONTROL = SOURCE
CONTROL_FILES = ('run.sh', 'check_go_json.py', 'required-regression-tests.json')
RESULT_FILES = ('source-sha.txt', 'go-version.txt', 'required-regression-tests.json',
                'pg-missing-optin.jsonl', 'pg-empty-dsn.jsonl', 'pg-operator-dsn.jsonl',
                'pg-nontest-name.jsonl', 'pg-positive.jsonl', 'diagnostics-race.jsonl',
                'original-wiki-regression.jsonl', 'benchmarks.log', 'result.txt')


def require(ok, code):
    if not ok:
        raise ValueError(code)


def validate(env):
    require(env.get('GITHUB_ACTIONS') == 'true' and
            env.get('RUNNER_ENVIRONMENT') == 'github-hosted', 'host_not_allowed')
    require(env.get('GITHUB_EVENT_NAME') == 'workflow_dispatch', 'event_not_allowed')
    require(env.get('GITHUB_REPOSITORY_ID') == '1341379570' and
            env.get('GITHUB_REPOSITORY') == 'suoak/WeKnora', 'repository_not_allowed')
    control = env.get('WIKI_DIAG_CONTROL_SHA', '')
    require(re.fullmatch('[0-9a-f]{40}', control) is not None, 'control_pin_invalid')
    require(control == env.get('GITHUB_WORKFLOW_SHA') == env.get('GITHUB_SHA'),
            'control_pin_mismatch')
    ref = env.get('GITHUB_WORKFLOW_REF', '')
    require(ref.startswith('suoak/WeKnora/.github/workflows/wiki-source-diagnostics.yml@')
            and len(ref) < 512 and not any(c in ref for c in '\r\n'), 'workflow_not_allowed')
    require(env.get('WIKI_DIAG_TARGET_SHA') == SOURCE, 'source_pin_not_allowed')
    return control


def git(root, *args):
    return subprocess.check_output(['git', '-C', str(root), '-c', 'core.fsmonitor=false',
                                    *args], timeout=30, stderr=subprocess.DEVNULL)


def evidence_dir(env):
    require(bool(env.get('RUNNER_TEMP')), 'temporary_root_missing')
    root = Path(env['RUNNER_TEMP']).resolve(strict=True)
    result = root / 'wiki-source-diagnostics-merge'
    require(not result.is_symlink(), 'evidence_path_invalid')
    result.mkdir(exist_ok=True)
    require(result.resolve().parent == root, 'evidence_path_invalid')
    return result


def verify_checkouts(env, control_root, target_root):
    control = validate(env)
    require(git(control_root, 'rev-parse', 'HEAD').decode().strip() == control,
            'control_checkout_mismatch')
    require(not git(control_root, 'status', '--porcelain=v1', '--untracked-files=all'),
            'control_dirty')
    require(git(target_root, 'rev-parse', 'HEAD').decode().strip() == SOURCE,
            'target_checkout_mismatch')
    require(git(target_root, 'rev-parse', 'HEAD^{tree}').decode().strip() == TREE,
            'target_tree_mismatch')
    require(not git(target_root, 'status', '--porcelain=v1', '--untracked-files=all'),
            'target_dirty')
    return control


def prepare(env, control_root, target_root):
    control = verify_checkouts(env, control_root, target_root)
    out = evidence_dir(env)
    workflow = control_root / '.github/workflows/wiki-source-diagnostics.yml'
    require(not workflow.is_symlink() and workflow.read_bytes() == git(
        control_root, 'show', control + ':.github/workflows/wiki-source-diagnostics.yml'),
        'workflow_control_mismatch')
    (out / 'workflow-control.yml').write_bytes(workflow.read_bytes())
    hashes = {}
    for name in CONTROL_FILES:
        path = 'scripts/ci/wiki_source_diagnostics/' + name
        pinned = git(target_root, 'show', RUNNER_CONTROL + ':' + path)
        actual = target_root / path
        require(not actual.is_symlink() and actual.read_bytes() == pinned,
                'runner_control_mismatch')
        hashes[path] = hashlib.sha256(pinned).hexdigest()
        (out / ('runner-control-' + name)).write_bytes(pinned)
    record = {
        'repository_id': '1341379570', 'repository': 'suoak/WeKnora',
        'workflow_control_sha': control,
        'workflow_control_tree': git(control_root, 'rev-parse', 'HEAD^{tree}').decode().strip(),
        'workflow_ref': env['GITHUB_WORKFLOW_REF'],
        'workflow_file_sha256': hashlib.sha256(workflow.read_bytes()).hexdigest(),
        'target_source_sha': SOURCE, 'target_tree': TREE,
        'runner_control_sha': RUNNER_CONTROL, 'runner_control_tree': TREE,
        'runner_files_sha256': hashes,
        'executor_argv': ['bash', 'scripts/ci/wiki_source_diagnostics/run.sh'],
        'complete_command_program': 'runner-control-run.sh',
        'exact_regression_names': 'runner-control-required-regression-tests.json',
        'command_evidence': 'Pinned full command program plus per-command JSON results; no secret-bearing shell xtrace',
    }
    (out / 'provenance.json').write_text(json.dumps(record, indent=2) + '\n', encoding='utf-8')


def finish(env, control_root, target_root):
    verify_checkouts(env, control_root, target_root)
    out = evidence_dir(env)
    require((out / 'provenance.json').is_file(), 'provenance_missing')
    value = env.get('WIKI_DIAG_RUNNER_EXIT', '')
    require(re.fullmatch('[0-9]{1,3}', value) is not None and int(value) <= 255,
            'runner_exit_invalid')
    code = int(value)
    if code == 0:
        require(all((out / n).is_file() and not (out / n).is_symlink()
                    and (out / n).stat().st_size > 0 for n in RESULT_FILES),
                'mandatory_result_missing')
        require((out / 'source-sha.txt').read_bytes() == (SOURCE + '\n').encode(),
                'result_source_mismatch')
        require((out / 'result.txt').read_bytes() == b'all-gates-passed\n',
                'runner_result_incomplete')
    hashes = {f.name: hashlib.sha256(f.read_bytes()).hexdigest()
              for f in out.iterdir() if f.is_file() and not f.is_symlink()
              and f.name != 'runner-result.json'}
    (out / 'runner-result.json').write_text(json.dumps({
        'runner_exit': code, 'status': 'passed' if code == 0 else 'failed',
        'workflow_control_sha': env['WIKI_DIAG_CONTROL_SHA'],
        'target_source_sha': SOURCE, 'target_tree': TREE, 'files_sha256': hashes,
    }, indent=2) + '\n', encoding='utf-8')


if __name__ == '__main__':
    try:
        control_root = Path(__file__).resolve().parents[3]
        target_root = control_root.parent / 'target'
        require(sys.argv[1:] in (['prepare'], ['finish']), 'mode_invalid')
        {'prepare': prepare, 'finish': finish}[sys.argv[1]](os.environ, control_root, target_root)
    except (ValueError, OSError, subprocess.SubprocessError):
        print('dispatch_provenance_guard_failed', file=sys.stderr)
        sys.exit(1)
