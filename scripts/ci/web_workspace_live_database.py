"""Read-only PostgreSQL oracle for real indexed dimensions and source proof."""
import argparse
import json
from pathlib import Path
import re
import shlex

from office_test_remote import connect
from web_workspace_http_fixtures import open_verified_fixture_api


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--manifest', type=Path, required=True)
    parser.add_argument('--corpus', type=Path, required=True)
    parser.add_argument('--answer', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    manifest = json.loads(args.manifest.read_text(encoding='utf-8'))
    corpus = json.loads(args.corpus.read_text(encoding='utf-8'))
    answer = json.loads(args.answer.read_text(encoding='utf-8'))
    ids = [row['knowledge_id'] for row in corpus['spaces'].values()]
    message = answer['assistant_history'][0]['id']
    assert all(re.fullmatch(r'[0-9a-f-]{36}', value) for value in ids + [message])
    wanted = ','.join("'" + value + "'" for value in ids)
    sql = f"""BEGIN READ ONLY;
SELECT json_agg(x) FROM (
 SELECT k.id AS knowledge_id,k.tenant_id,e.dimension,
 vector_dims(e.embedding) AS actual_vector_dimensions,count(*) AS embedding_rows
 FROM knowledges k JOIN embeddings e ON e.knowledge_id=k.id
 WHERE k.id IN ({wanted}) AND e.embedding IS NOT NULL
 GROUP BY k.id,k.tenant_id,e.dimension,vector_dims(e.embedding) ORDER BY k.tenant_id
) x;
SELECT jsonb_build_object('message_id',id,
 'verified',execution_context::jsonb->'knowledge_evidence_verified',
 'proof',COALESCE(execution_context::jsonb->'knowledge_evidence','[]'::jsonb))
 FROM messages WHERE id='{message}';
COMMIT;
"""
    with open_verified_fixture_api(manifest):
        with connect() as remote:
            container = manifest['project'] + '-postgres'
            # No environment/credential inspection; peer auth inside the exact task PG container.
            command = 'docker exec -i ' + shlex.quote(container) + ' psql -X -q -A -t -U postgres -d cross_workspace_live_qa -v ON_ERROR_STOP=1'
            stdin, stdout, stderr = remote.exec_command(command, timeout=30)
            stdin.write(sql)
            stdin.channel.shutdown_write()
            raw = stdout.read().decode('utf-8')
            if stdout.channel.recv_exit_status():
                raise RuntimeError('Read-only task PostgreSQL oracle failed: ' + stderr.read().decode()[:300])
    lines = []
    decoder = json.JSONDecoder()
    remaining = raw.strip()
    while remaining:
        value, end = decoder.raw_decode(remaining)
        lines.append(value)
        remaining = remaining[end:].strip()
    assert len(lines) == 2
    vectors, proof = lines
    assert len(vectors) == 4
    for space, document in corpus['spaces'].items():
        row = next(row for row in vectors if row['knowledge_id'] == document['knowledge_id'])
        assert row['tenant_id'] == document['tenant_id']
        assert row['dimension'] == row['actual_vector_dimensions'] == document['embedding_dimension']
        assert row['embedding_rows'] >= 1
    assert proof['verified'] is True
    assert {ref['knowledge_id'] for ref in proof['proof']} == {corpus['spaces'][space]['knowledge_id'] for space in 'ABC'}
    # Retain source identities and version metadata only, never the source text.
    safe_proof = [{key: ref.get(key) for key in ('knowledge_id', 'knowledge_base_id', 'metadata')}
                  for ref in proof['proof']]
    receipt = dict(status='PASS', source_sha=manifest['source_sha'], transaction_read_only=True,
                   actual_indexed_vectors=vectors, verified_evidence_closure=safe_proof)
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf-8')
    print(json.dumps({'status': 'PASS', 'actual_dimensions': [row['actual_vector_dimensions'] for row in vectors],
                      'verified_source_count': len(safe_proof)}))


if __name__ == '__main__':
    main()
