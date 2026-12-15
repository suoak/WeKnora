"""Compare the unchanged real REST retrieval fixture with its retained baseline."""
import argparse
import datetime
import json
import math
import time

import knowledge_asset_acceptance as acceptance


def run(state, sha):
    client = acceptance.client(state)
    acceptance.asset_runtime(client, state, sha)
    directory = acceptance.ROOT / 'docs/development/knowledge-asset-protection/evidence'
    baseline = json.loads((directory / 'rest-before-p0.json').read_text(encoding='utf8'))
    expected = {row['id'] for row in state['asset_documents'].values()}
    assert expected == {row['knowledge_id'] for row in baseline['hashes']}
    rows = []
    for mode in ['bm25', 'vector', 'hybrid']:
        times, recall = [], []
        for sample in range(21):
            start = time.perf_counter()
            result = acceptance.call(client, state, 'POST', '/api/v1/knowledge-bases/' +
                state['asset_kb_id'] + '/hybrid-search', json={
                    'query_text': state['probe_marker'], 'match_count': 20,
                    'vector_threshold': 0, 'keyword_threshold': 0,
                    'disable_vector_match': mode == 'bm25', 'disable_keywords_match': mode == 'vector',
                })
            elapsed = (time.perf_counter() - start) * 1000
            if sample:
                times.append(elapsed)
                recall.append(len(expected & {row['knowledge_id'] for row in result['data']}) / len(expected))
        before = next(row for row in baseline['retrieval'] if row['mode'] == mode)
        p95 = sorted(times)[math.ceil(len(times) * .95) - 1]
        row = {'mode': mode, 'status': 'PASS' if min(recall) == 1 else 'FAIL',
               'samples': len(times), 'warmup_requests': 1, 'minimum_document_recall': min(recall),
               'baseline_p95_ms': before['p95_ms'], 'current_p95_ms': p95,
               'p95_ratio': p95 / before['p95_ms'], 'sample_latencies_ms': times}
        rows.append(row)
        print(json.dumps({key: value for key, value in row.items() if key != 'sample_latencies_ms'}), flush=True)
    receipt = {'source_sha': sha, 'baseline_sha': baseline['version']['commit_id'],
               'scope': 'same REST query, four original fixtures, same top K and thresholds; one warmup plus 20 samples per mode',
               'status': 'PARTIAL' if all(row['status'] == 'PASS' for row in rows) else 'FAIL',
               'recall_status': 'PASS' if all(row['status'] == 'PASS' for row in rows) else 'FAIL',
               'retrieval': rows, 'sql_before_after': {'status': 'NOT_RUN',
                   'reason': 'old baseline did not instrument SQL counts; do not manufacture a before measurement'},
               'observed_utc': datetime.datetime.now(datetime.timezone.utc).isoformat(),
               'limitations': ['small synthetic KB only; not a corpus-scale capacity benchmark',
                               'external embedding gateway and host load can affect timing',
                               'no agreed performance threshold; ratios are measurements, not an SLA acceptance']}
    (directory / 'retrieval-before-after.json').write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf8')
    print(json.dumps({'status': receipt['status'], 'recall_status': receipt['recall_status']}))
    return receipt['status']


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--source-sha', required=True)
    args = parser.parse_args()
    stored = json.loads(acceptance.crypto.crypt(acceptance.PRIVATE.read_bytes(), False))
    raise SystemExit(1 if run(stored, args.source_sha) == 'FAIL' else 0)
