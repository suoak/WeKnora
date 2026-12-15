"""Fresh, source-pinned REST fixtures; retain earlier fixtures and encrypted credentials.

Run one acceptance process at a time because the existing DPAPI state is shared.
"""
import argparse
import hashlib
import json
import time
import uuid

import knowledge_asset_acceptance as acceptance


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('action', choices=['seed', 'status', 'baseline', 'trash', 'restore', 'batch-formats',
                                          'physical-snapshot'])
    parser.add_argument('--source-sha', required=True)
    args = parser.parse_args()
    stored = json.loads(acceptance.crypto.crypt(acceptance.PRIVATE.read_bytes(), False))
    session = acceptance.client(stored)
    acceptance.asset_runtime(session, stored, args.source_sha)
    scenarios = stored.setdefault('fresh_upload_scenarios', {})
    if args.source_sha not in scenarios:
        assert args.action == 'seed', 'create the new fixture cohort explicitly first'
        scenarios[args.source_sha] = {'probe_marker': stored['probe_marker'],
                                     'fixture_run_id': uuid.uuid4().hex}
    scenario = scenarios[args.source_sha]
    state = {**scenario, 'base_url': stored['base_url'], 'login': stored['login']}
    save_original = acceptance.save

    def persist(updated):
        scenarios[args.source_sha] = {key: value for key, value in updated.items()
                                     if key not in ['base_url', 'login']}
        save_original(stored)

    acceptance.save = persist
    evidence = acceptance.ROOT / 'docs/development/knowledge-asset-protection/evidence'
    filename = evidence / ('fresh-upload-' + args.source_sha[:9] + '.json')

    def report(updated):
        rows = []
        for name, document in updated.get('asset_documents', {}).items():
            current = acceptance.call(session, state, 'GET', '/api/v1/knowledge/' + document['id'])['data']
            document['latest'] = current
            rows.append({'file': name, 'knowledge_id': document['id'],
                         'parse_status': current.get('parse_status'),
                         'enable_status': current.get('enable_status'),
                         'folder_preserved': current.get('folder_path') == updated.get('asset_folder'),
                         'sha256': document['sha256'], 'size': document['size']})
        persist(updated)
        receipt = {'source_sha': args.source_sha, 'scope': 'fresh uploads through the deployed parser and worker',
                   'knowledge_base_id': updated.get('asset_kb_id'), 'documents': rows,
                   'status': 'PASS' if len(rows) == 4 and all(
                       row['parse_status'] == 'completed' and row['folder_preserved'] for row in rows) else 'PARTIAL'}
        filename.write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf8')
        print(json.dumps(receipt))

    acceptance.status = report
    if args.action == 'seed':
        acceptance.seed(state)
    elif args.action == 'status':
        report(state)
    elif args.action == 'physical-snapshot':
        from knowledge_asset_resource_probe import probe
        word = state['asset_documents']['asset-p0-original.docx']
        assert state.get('trash_records'), 'only probe the explicitly deleted new fixture cohort'
        phase = 'after' if word.get('after_restore') else 'during'
        snapshot = probe(state, args.source_sha)
        expected = {document['id']: document['sha256'] for document in state['asset_documents'].values()}
        sources = [row for row in snapshot['resources'] if row['relation'] == 'source_file']
        hashes_ok = len(sources) == 4 and all(row['status'] == 'PASS' and
            row.get('sha256') == expected[row['knowledge_id']] for row in sources)
        observations = state.setdefault('physical_observations', {})
        observations[phase] = snapshot
        checks = [{'check': phase + ' original resource bytes match all four uploads',
                   'status': 'PASS' if hashes_ok else 'FAIL'}]
        if phase == 'after':
            checks.append({'check': 'resource IDs, relations, sizes and Hashes unchanged during/after restore',
                           'status': 'PASS' if observations.get('during', {}).get('resources') ==
                           snapshot['resources'] else 'FAIL'})
        persist(state)
        receipt = {'source_sha': args.source_sha, 'scope': 'read-only physical probe of new fixtures only',
                   'checks': checks, 'status': 'PASS' if all(row['status'] == 'PASS' for row in checks) else 'FAIL',
                   'observations': observations, 'independent_attachment_upload': 'NOT_RUN'}
        filename.with_name(filename.stem + '-physical.json').write_text(
            json.dumps(receipt, indent=2) + '\n', encoding='utf8')
        print(json.dumps({'source_sha': args.source_sha, 'phase': phase,
                          'status': receipt['status'], 'checks': checks,
                          'resources': len(snapshot['resources'])}))
    elif args.action == 'baseline':
        checks = []
        for name, document in state['asset_documents'].items():
            current = acceptance.call(session, state, 'GET', '/api/v1/knowledge/' + document['id'])['data']
            assert current['parse_status'] == 'completed', 'fresh parser must complete before lifecycle testing'
            response = session.get(state['base_url'] + '/api/v1/knowledge/' + document['id'] + '/download', timeout=60)
            digest = hashlib.sha256(response.content).hexdigest()
            document['baseline_chunks'] = acceptance.call(
                session, state, 'GET', '/api/v1/chunks/' + document['id'] + '?page_size=100')['data']
            checks.append({'file': name, 'check': 'fresh download Hash and parsed chunks',
                           'sha256': digest, 'status': 'PASS' if response.status_code == 200
                           and digest == document['sha256'] and document['baseline_chunks'] else 'FAIL'})
            persist(state)
        expected = {document['id'] for document in state['asset_documents'].values()}
        for mode in ['bm25', 'vector', 'hybrid']:
            start = time.perf_counter()
            response = acceptance.call(session, state, 'POST',
                '/api/v1/knowledge-bases/' + state['asset_kb_id'] + '/hybrid-search',
                json={'query_text': state['probe_marker'], 'match_count': 20,
                      'vector_threshold': 0, 'keyword_threshold': 0,
                      'disable_vector_match': mode == 'bm25', 'disable_keywords_match': mode == 'vector'})
            found = {row['knowledge_id'] for row in response['data']}
            checks.append({'check': mode + ' full fresh cohort recall', 'elapsed_ms': round(
                (time.perf_counter() - start) * 1000, 2),
                'status': 'PASS' if expected <= found else 'FAIL',
                'matched_documents': len(expected & found), 'expected_documents': len(expected)})
        receipt = {'source_sha': args.source_sha, 'scope': 'fresh REST parser, original bytes and retrieval',
                   'checks': checks, 'status': 'PASS' if all(row['status'] == 'PASS' for row in checks) else 'FAIL',
                   'p95': 'NOT_RUN', 'sql_query_count': 'NOT_RUN'}
        filename.with_name(filename.stem + '-baseline.json').write_text(
            json.dumps(receipt, indent=2) + '\n', encoding='utf8')
        print(json.dumps(receipt))
    else:
        # Preserve prior-version evidence before the existing helper writes its receipt.
        names = {'trash': 'rest-delete.json', 'restore': 'rest-restore.json',
                 'batch-formats': 'rest-batch-formats.json'}
        destination = evidence / names[args.action]
        if destination.exists():
            old = json.loads(destination.read_text(encoding='utf8'))
            if old.get('source_sha') != args.source_sha:
                archive = destination.with_name(destination.stem + '-' + str(old.get('source_sha', 'legacy'))[:9] + '.json')
                if not archive.exists():
                    archive.write_bytes(destination.read_bytes())
        functions = {'trash': acceptance.trash, 'restore': acceptance.restore,
                     'batch-formats': acceptance.batch_formats}
        functions[args.action](state, args.source_sha)
        destination.with_name(filename.stem + '-' + args.action + '.json').write_bytes(destination.read_bytes())


if __name__ == '__main__':
    main()
