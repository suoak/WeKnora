"""Exact de5 test-only cap/worker observer overlay. Does not build or run."""
import argparse
import hashlib
import json
from pathlib import Path

BASE = 'de5c031724e0b8679d28dd0af5993a30e8b2e900'
MCP = 'internal/application/service/portal_mcp.go'
BATCH = 'internal/application/service/portal_search_batch.go'
EXPECTED = {MCP: '89f45588de785947ec49d755c4751f96d2b5e3420ee463677eae5d132dc350b7',
            BATCH: '874990283cfaf558e97565b6fce3d9368b083eda7610e7b4145345fefd3ff4c7'}


def transform(path, text):
    if hashlib.sha256(text.encode()).hexdigest() != EXPECTED[path]:
        raise ValueError('source differs from reviewed exact de5; no unsafe/adaptive overlay')
    if path == BATCH:
        original = '\t\treturn defaultMultiStoreFanoutLimit'
        inserted = ('\t\tif limit, ok := portalParallelismLimit(ctx); ok {\n'
                    '\t\t\treturn limit\n\t\t}\n')
        replacement = inserted + original
    else:
        original = '\t\tgroup.Go(func() error {\n'
        inserted = '\t\t\tworkerDone := portalParallelismWorker(ctx)\n\t\t\tdefer workerDone()\n'
        replacement = original + inserted
    if text.count(original) != 1:
        raise ValueError('exact singleton call site required')
    constant = 'portalParallelismCapOverlayBase' if path == BATCH else 'portalParallelismWorkerOverlayBase'
    footer = '\nconst ' + constant + ' = "' + BASE + '"\n'
    output = text.replace(original, replacement) + footer
    assert output.removesuffix(footer).replace(inserted, '', 1) == text
    return output


def prepare(worktree, outdir):
    worktree, outdir = worktree.resolve(), outdir.resolve()
    outdir.mkdir(parents=True, exist_ok=False)
    replacements, manifest = {}, {}
    for path in [MCP, BATCH]:
        text = (worktree / path).read_text(encoding='utf-8').replace('\r\n', '\n')
        output = transform(path, text)
        target = outdir / Path(path).name
        target.write_text(output, encoding='utf-8')
        replacements[str(worktree / path)] = str(target)
        manifest[path] = {'original_lf_sha256': EXPECTED[path],
                          'overlay_lf_sha256': hashlib.sha256(output.encode()).hexdigest()}
    (outdir / 'overlay.json').write_text(json.dumps({'Replace': replacements}, indent=2) + '\n')
    (outdir / 'manifest.json').write_text(json.dumps({'compiled_baseline_sha': BASE,
        'source_default_override_enabled': False, 'allowed_trusted_limits': [4, 8],
        'production_files_modified': False, 'files': manifest}, indent=2) + '\n')
    return manifest


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--worktree', type=Path, required=True)
    parser.add_argument('--outdir', type=Path, required=True)
    args = parser.parse_args()
    print(json.dumps(prepare(args.worktree, args.outdir)))
