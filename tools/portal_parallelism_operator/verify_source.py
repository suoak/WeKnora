"""Local static boundaries only. Does not build, run SQL, invoke models or CI."""
import hashlib
import json
from pathlib import Path
import subprocess

ROOT = Path(__file__).resolve().parents[2]
BASE = 'de5c031724e0b8679d28dd0af5993a30e8b2e900'


def text(name):
    return (ROOT / name).read_text(encoding='utf-8').replace('\r\n', '\n')


def main():
    protected = ['internal/application/access', 'internal/mcpserver', 'internal/types',
        'internal/application/repository', 'internal/application/service/portal_mcp.go',
        'internal/application/service/portal_search_batch.go', 'internal/application/service/portal_candidate_work.go',
        'internal/application/service/portal_mcp_models.go', 'internal/config', '.github/workflows']
    subprocess.run(['git', '-C', str(ROOT), 'diff', '--exit-code', BASE, '--', *protected], check=True)
    harness = text('internal/router/portal_batch_parallelism_operator_test.go')
    assert harness.startswith('//go:build portal_parallelism_operator && linux\n')
    assert 'input.RuntimeSHA != controlledBatchParallelismBase' in harness
    assert '(input.Parallelism != 4 && input.Parallelism != 8)' in harness
    assert 'PortalBatchParallelismCompiledBase()' in harness
    assert 'WithPortalSetProof' not in harness and 'WithPortalLexicalScalarTransport' not in harness
    assert 'FreshPortalFinalReadFacts' not in harness
    assert '"limit": 10' in harness and '"mode": "hybrid"' in harness
    assert 'unix.ST_RDONLY' in harness and 'stackMode: "none"' in harness
    helper = text('internal/application/service/portal_parallelism_operator.go')
    assert 'os.Getenv' not in helper and 'gorm' not in helper and 'Revalidate' not in helper
    assert '(limit != 4 && limit != 8)' in helper
    assert text('internal/application/service/portal_candidate_work.go').count('portalCandidateWorkSlots  = 32') == 1
    driver = 'internal/router/personal_rank_controlled_sql_driver_test.go'
    assert hashlib.sha256(text(driver).encode()).hexdigest() == '88ec0307339f9bbad9c1e47a0b90f5b5404111236186972afbeea55679fa1817'
    sources = ['internal/application/service/portal_parallelism_operator.go',
               'internal/application/service/portal_parallelism_operator_test.go',
               'internal/application/service/portal_parallelism_readonly_binding.go',
               'internal/router/portal_batch_parallelism_operator_test.go',
               'internal/router/portal_batch_parallelism_default_test.go',
               'internal/router/portal_batch_parallelism_summary_test.go', driver]
    value = {'compiled_baseline_sha': BASE, 'production_core_identical': True,
             'ci_workflows_unchanged': True, 'scalar_C_G_optimizations_absent': True,
             'candidate_reservation_unweighted_32_unchanged': True,
             'checked': 'static_only_not_runtime_validation',
             'lf_source_sha256': {p: hashlib.sha256(text(p).encode()).hexdigest() for p in sources}}
    print(json.dumps(value, indent=2))


if __name__ == '__main__':
    main()
