"""Retain exact CI observations; zero-test/failed/unrun jobs cannot be a pass."""
import argparse
import hashlib
import json
import os
from pathlib import Path

TASK_PACKAGE = 'github.com/Tencent/WeKnora/internal/runtime/taskruntime'
CONTAINER_PACKAGE = 'github.com/Tencent/WeKnora/internal/container'
EXPECTED_TESTS = {
    'TestDefaultCombinedKeepsRedisAndLiteOrder', 'TestEnqueueOnlyCannotRegisterOrStartConsumers',
    'TestSplitScopesRejectLiteBeforeAnyWork', 'TestConsumerWorkerKeepsFollowupEnqueueAndConsumerActivation',
    'TestRegistrationErrorsDoNotStartConsumerAndMissingWiringIsAtomic', 'TestUnsupportedApplicationRolesRefuse',
    'TestActualDefaultContainerUsesTaskAssemblyBoundary', 'TestActualRoleEntryRejectsBeforeCallingLegacyBuilder',
}


def events(path):
    result = []
    if path.exists():
        for line in path.read_text(encoding='utf8', errors='replace').splitlines():
            try:
                value = json.loads(line)
                if isinstance(value, dict):
                    result.append(value)
            except ValueError:
                pass  # Compiler text remains in the original raw log.
    return result


def exit_code(path):
    try:
        return int(path.read_text().strip())
    except (OSError, ValueError):
        return None


def summarize(folder, outcomes):
    task = events(folder/'taskruntime-race.jsonl')
    adapter = events(folder/'container-compile.jsonl')
    passed = {e['Test'] for e in task if e.get('Package') == TASK_PACKAGE and e.get('Action') == 'pass'
              and e.get('Test') and '/' not in e['Test']}
    task_clean = not any(e.get('Action') in ('fail', 'skip') for e in task)
    task_ok = (exit_code(folder/'taskruntime-exit.txt') == 0 and outcomes.get('task') == 'success' and task_clean and
               passed == EXPECTED_TESTS and any(e.get('Action') == 'pass' and not e.get('Test') and
                   e.get('Package') == TASK_PACKAGE for e in task))
    adapter_ok = (exit_code(folder/'container-exit.txt') == 0 and outcomes.get('adapter') == 'success' and
                  not any(e.get('Test') or e.get('Action') in ('fail', 'skip') for e in adapter) and
                  any(e.get('Action') == 'pass' and e.get('Package') == CONTAINER_PACKAGE for e in adapter))
    return {'passed': task_ok and adapter_ok and outcomes.get('source') == 'success',
            'step_outcomes': outcomes, 'taskruntime_race': {'passed': task_ok, 'top_level_pass': len(passed),
                'expected_test_names': sorted(EXPECTED_TESTS)},
            'default_container_compile_link': {'passed': adapter_ok, 'test_functions_executed':
                sum(e.get('Action') == 'run' and bool(e.get('Test')) for e in adapter)},
            'full_app_started': False, 'database_or_redis_services_started': False,
            'full_process_role_separation_verified': False, 'scheduler_singleton_verified': False}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--evidence', type=Path, required=True)
    args = parser.parse_args()
    folder = args.evidence
    folder.mkdir(exist_ok=True)
    report = summarize(folder, {'source': os.environ.get('SOURCE_OUTCOME'), 'task': os.environ.get('TASK_OUTCOME'),
                                'adapter': os.environ.get('ADAPTER_OUTCOME')})
    source = folder/'source-sha.txt'
    report.update(source_sha=source.read_text().strip() if source.exists() else None,
                  run_id=os.environ.get('GITHUB_RUN_ID'), run_attempt=os.environ.get('GITHUB_RUN_ATTEMPT'))
    report['original_files_sha256'] = {p.name: hashlib.sha256(p.read_bytes()).hexdigest()
                                     for p in folder.iterdir() if p.is_file() and p.name not in ('manifest.json', 'SHA256SUMS')}
    (folder/'manifest.json').write_text(json.dumps(report, indent=2), encoding='utf8')
    files = sorted(p for p in folder.iterdir() if p.is_file() and p.name != 'SHA256SUMS')
    (folder/'SHA256SUMS').write_text(''.join(hashlib.sha256(p.read_bytes()).hexdigest()+'  '+p.name+'\n' for p in files), encoding='utf8')
    print(json.dumps({'passed': report['passed'], 'taskruntime_race_passed': report['taskruntime_race']['passed'],
                      'adapter_compile_link_passed': report['default_container_compile_link']['passed']}))
    if not report['passed']:
        raise SystemExit(1)


if __name__ == '__main__':
    main()
