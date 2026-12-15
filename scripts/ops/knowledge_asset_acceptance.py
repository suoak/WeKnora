"""Real REST acceptance fixtures in the authorized KnowHub test application.

Only creates new, uniquely named assets in the logged-in test user's workspace.
Credentials/full responses stay CurrentUser-DPAPI protected outside the repo.
"""
import argparse
import hashlib
import importlib.util
import json
from pathlib import Path
import uuid
import math
import time

import requests

ROOT = Path(__file__).resolve().parents[2]
PRIVATE = Path('E:/AIData/Codex/secure/knowhub-asset-p0-acceptance.dpapi')
spec = importlib.util.spec_from_file_location('task_crypto', 'E:/AIData/Codex/sourceid-ssh.py')
crypto = importlib.util.module_from_spec(spec)
spec.loader.exec_module(crypto)


def save(state):
    PRIVATE.write_bytes(crypto.crypt(json.dumps(state).encode(), True))


def client(state):
    assert state['base_url'] == 'http://172.30.232.42:8080'
    session = requests.Session()
    session.trust_env = False
    session.headers['Authorization'] = 'Bearer ' + state['login']['token']
    return session


def call(session, state, method, route, **kwargs):
    response = session.request(method, state['base_url'] + route, timeout=120, **kwargs)
    if response.status_code not in [200, 201, 202]:
        raise RuntimeError(f'{method} {route} HTTP {response.status_code}')
    result = response.json()
    if result.get('success') is False:
        raise RuntimeError(f'{method} {route} refused')
    return result


def fixtures(state):
    from docx import Document
    from openpyxl import load_workbook

    directory = ROOT / 'docs/development/knowledge-asset-protection/evidence/local/rest-fixtures'
    directory.mkdir(parents=True, exist_ok=True)
    marker = state.setdefault('probe_marker', 'quartzretention' + uuid.uuid4().hex[:10])
    upstream = ROOT / 'internal/infrastructure/docparser/anydoc/testdata/upstream'
    docx = directory / 'asset-p0-original.docx'
    xlsx = directory / 'asset-p0-original.xlsx'
    pdf = directory / 'asset-p0-original.pdf'
    markdown = directory / 'asset-p0-original.md'
    if not docx.exists():
        document = Document(upstream / 'docx/text.docx')
        document.add_heading('KnowHub asset recovery acceptance', 1)
        document.add_paragraph(marker + ' original Word source with its unchanged embedded image.')
        document.save(docx)
    if not xlsx.exists():
        workbook = load_workbook(upstream / 'xlsx/sheet.xlsx')
        sheet = workbook.create_sheet('Asset recovery')
        sheet.append(['Asset marker', 'Organization asset', 'Retained original'])
        sheet.append([marker, 'Quartz project knowledge', 731])
        workbook.save(xlsx)
    if not pdf.exists():
        text = ('BT /F1 16 Tf 72 760 Td (' + marker + ') Tj 0 -30 Td '
                '(KnowHub original PDF asset recovery acceptance.) Tj ET').encode('ascii')
        objects = [b'<< /Type /Catalog /Pages 2 0 R >>',
                   b'<< /Type /Pages /Kids [3 0 R] /Count 1 >>',
                   b'<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] '
                   b'/Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>',
                   b'<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>',
                   b'<< /Length ' + str(len(text)).encode() + b' >>\nstream\n' + text + b'\nendstream']
        output = bytearray(b'%PDF-1.4\n')
        offsets = [0]
        for number, item in enumerate(objects, 1):
            offsets.append(len(output))
            output.extend(str(number).encode() + b' 0 obj\n' + item + b'\nendobj\n')
        start = len(output)
        output.extend(b'xref\n0 6\n0000000000 65535 f \n')
        for offset in offsets[1:]:
            output.extend(f'{offset:010d} 00000 n \n'.encode())
        output.extend(f'trailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n{start}\n%%EOF\n'.encode())
        pdf.write_bytes(output)
    if not markdown.exists():
        markdown.write_text('# Quartz project recovery\n\n' + marker +
                            '\n\nOrganization knowledge retains its original identity, folder, tags and bytes.\n', encoding='utf8')
    return [docx, pdf, xlsx, markdown]


def seed(state):
    session = client(state)
    files = fixtures(state)
    save(state)
    if not state.get('asset_kb_id'):
        models = call(session, state, 'GET', '/api/v1/models')['data']
        policy = call(session, state, 'GET', '/api/v1/models/default-policy')
        embedding = (policy.get('embedding') or {}).get('id')
        if not embedding:
            embedding = next(row['id'] for row in models if row['type'] == 'Embedding' and row['status'] == 'active')
        summary = next(row['id'] for row in models if row['type'] == 'KnowledgeQA' and row['status'] == 'active')
        response = call(session, state, 'POST', '/api/v1/knowledge-bases', json={
            'name': 'Asset P0 acceptance ' + state['probe_marker'][-10:], 'type': 'document',
            'description': 'Disposable, newly created test fixtures for original asset recovery.',
            'embedding_model_id': embedding, 'summary_model_id': summary,
            'indexing_strategy': {'vector_enabled': True, 'keyword_enabled': True,
                                  'wiki_enabled': True, 'graph_enabled': False},
            'chunking_config': {'chunk_size': 512, 'chunk_overlap': 50},
        })
        state['asset_kb_id'] = response['data']['id']
        save(state)
    kb = state['asset_kb_id']
    if not state.get('asset_tag_id'):
        tag = call(session, state, 'POST', f'/api/v1/knowledge-bases/{kb}/tags',
                   json={'name': 'Asset original retained', 'color': '#1765ad'})
        state['asset_tag_id'] = tag['data']['id']
        save(state)
    documents = state.setdefault('asset_documents', {})
    for file in files:
        if file.name in documents:
            continue
        with file.open('rb') as stream:
            response = call(session, state, 'POST', f'/api/v1/knowledge-bases/{kb}/knowledge/file',
                            data={'tag_ids': state['asset_tag_id']},
                            files={'file': (file.name, stream, 'application/octet-stream')})
        document = response['data']
        documents[file.name] = {'id': document['id'], 'upload': document,
                                'sha256': hashlib.sha256(file.read_bytes()).hexdigest(),
                                'size': file.stat().st_size}
        save(state)
        print(json.dumps({'file': file.name, 'status': 'PASS', 'operation': 'real REST upload accepted',
                          'knowledge_id': document['id'], 'parse_status': document.get('parse_status')}))
    call(session, state, 'POST', '/api/v1/knowledge/folder', json={
        'kb_id': kb, 'knowledge_ids': [row['id'] for row in documents.values()],
        'folder_path': 'asset-p0/original-location'})
    state['asset_folder'] = 'asset-p0/original-location'
    save(state)
    status(state)


def status(state):
    session = client(state)
    results = []
    for name, document in state.get('asset_documents', {}).items():
        response = call(session, state, 'GET', '/api/v1/knowledge/' + document['id'])
        row = response['data']
        document['latest'] = row
        results.append({'file': name, 'knowledge_id': document['id'],
                        'parse_status': row.get('parse_status'), 'enable_status': row.get('enable_status'),
                        'folder_preserved': row.get('folder_path') == state.get('asset_folder'),
                        'original_sha256': document['sha256'], 'original_size': document['size']})
    save(state)
    destination = ROOT / 'docs/development/knowledge-asset-protection/evidence/rest-upload-baseline.json'
    receipt = {'scope': 'real test application REST upload/parse; not deletion/restore acceptance',
               'status': 'PASS' if results and all(r['parse_status'] == 'completed' for r in results) else 'PARTIAL',
               'knowledge_base_id': state.get('asset_kb_id'), 'documents': results}
    destination.write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf8')
    print(json.dumps(receipt))


def baseline(state):
    session = client(state)
    info = call(session, state, 'GET', '/api/v1/system/info')
    info = info.get('data', info)
    version = {key: info.get(key) for key in ['version', 'commit_id', 'db_version']}
    hashes = []
    for name, document in state['asset_documents'].items():
        response = session.get(state['base_url'] + '/api/v1/knowledge/' + document['id'] + '/download', timeout=30)
        digest = hashlib.sha256(response.content).hexdigest()
        passed = response.status_code == 200 and digest == document['sha256']
        hashes.append({'file': name, 'knowledge_id': document['id'], 'status': 'PASS' if passed else 'FAIL',
                       'upload_sha256': document['sha256'], 'download_sha256': digest,
                       'download_size': len(response.content)})
        chunks = call(session, state, 'GET', '/api/v1/chunks/' + document['id'] + '?page_size=100')['data']
        document['baseline_chunks'] = chunks
        document['baseline_download_sha256'] = digest
        save(state)
    expected = {row['id'] for row in state['asset_documents'].values()}
    timings = []
    for mode in ['bm25', 'vector', 'hybrid']:
        latencies = []
        recalls = []
        for iteration in range(21):
            start = time.perf_counter()
            response = call(session, state, 'POST', '/api/v1/knowledge-bases/' + state['asset_kb_id'] + '/hybrid-search',
                json={'query_text': state['probe_marker'], 'match_count': 20,
                      'vector_threshold': 0, 'keyword_threshold': 0,
                      'disable_vector_match': mode == 'bm25', 'disable_keywords_match': mode == 'vector'})
            elapsed = (time.perf_counter() - start) * 1000
            ids = {row['knowledge_id'] for row in response['data']}
            if iteration:
                latencies.append(elapsed)
                recalls.append(len(ids & expected) / len(expected))
        latencies.sort()
        timings.append({'mode': mode, 'samples': len(latencies),
                        'p95_ms': latencies[math.ceil(len(latencies) * .95) - 1],
                        'minimum_document_recall': min(recalls),
                        'status': 'PASS' if min(recalls) == 1 else 'FAIL',
                        'sql_query_count': {'status': 'NOT_RUN', 'reason': 'baseline image has no per-request SQL counter'}})
        print(json.dumps(timings[-1]))
    state['baseline_system'] = version
    save(state)
    receipt = {'scope': 'real REST baseline before P0 deployment', 'version': version, 'hashes': hashes,
               'retrieval': timings, 'status': 'PASS' if all(row['status'] == 'PASS' for row in hashes + timings) else 'FAIL'}
    destination = ROOT / 'docs/development/knowledge-asset-protection/evidence/rest-before-p0.json'
    destination.write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf8')
    print(json.dumps({'status': receipt['status'], 'version': version, 'original_hashes': hashes}))


def asset_runtime(session, state, sha):
    if len(sha) != 40 or any(char not in '0123456789abcdef' for char in sha):
        raise ValueError('mutating acceptance requires the exact deployed P0 SHA')
    info = call(session, state, 'GET', '/api/v1/system/info')
    info = info.get('data', info)
    from knowledge_asset_deploy_application import expected_schema
    if info.get('commit_id') != sha or info.get('db_version') != expected_schema(sha):
        raise RuntimeError('P0 runtime/schema mismatch; never delete using an old application')
    call(session, state, 'GET', '/api/v1/knowledge-assets/recycle-bin?scope=mine&page_size=100')


def trash(state, sha):
    session = client(state)
    asset_runtime(session, state, sha)
    document = state['asset_documents']['asset-p0-original.docx']
    before = call(session, state, 'GET', '/api/v1/knowledge/' + document['id'])['data']
    if before['parse_status'] != 'completed':
        raise RuntimeError('completed-document scenario is not ready')
    document['before_trash'] = before
    operation = state.setdefault('trash_operation', uuid.uuid4().hex)
    save(state)
    request = {'ids': [document['id']], 'operation_id': operation}
    response = call(session, state, 'POST', '/api/v1/knowledge-assets/trash', json=request)
    records = response['data']['records']
    state['trash_records'] = records
    save(state)
    assert len(records) == 1 and records[0]['knowledge_id'] == document['id'] and records[0]['state'] == 'trashed'
    checks = []
    for route in ['/api/v1/knowledge/' + document['id'],
                  '/api/v1/knowledge/' + document['id'] + '/download',
                  '/api/v1/chunks/' + document['id']]:
        result = session.get(state['base_url'] + route, timeout=20)
        checks.append({'check': route, 'http_status': result.status_code,
                       'status': 'PASS' if result.status_code in [403, 404, 410] else 'FAIL'})
    chunks = document['baseline_chunks']
    assert chunks, 'the original document must have real parsed chunks'
    route = '/api/v1/chunks/by-id/' + chunks[0]['id']
    result = session.get(state['base_url'] + route, timeout=20)
    checks.append({'check': 'direct Chunk ID', 'http_status': result.status_code,
                   'status': 'PASS' if result.status_code in [403, 404, 410] else 'FAIL'})
    repeated = call(session, state, 'POST', '/api/v1/knowledge-assets/trash', json=request)
    checks.append({'check': 'idempotent ordinary delete',
                   'status': 'PASS' if repeated['data']['records'] == records else 'FAIL'})
    page = call(session, state, 'GET', '/api/v1/knowledge-assets/recycle-bin?scope=mine&knowledge_base_id=' +
                state['asset_kb_id'] + '&page_size=100')['data']
    matches = [row for row in page['items'] if row['knowledge_id'] == document['id']]
    checks.append({'check': 'own recycle entry with current restore authority',
                   'status': 'PASS' if len(matches) == 1 and matches[0]['can_restore'] else 'FAIL'})
    remaining = {row['id'] for row in state['asset_documents'].values()} - {document['id']}
    for mode in ['bm25', 'vector', 'hybrid']:
        response = call(session, state, 'POST', '/api/v1/knowledge-bases/' + state['asset_kb_id'] + '/hybrid-search',
            json={'query_text': state['probe_marker'], 'match_count': 20,
                  'vector_threshold': 0, 'keyword_threshold': 0,
                  'disable_vector_match': mode == 'bm25', 'disable_keywords_match': mode == 'vector'})
        ids = {row['knowledge_id'] for row in response['data']}
        checks.append({'check': mode + ' delete isolation and healthy sibling recall',
                       'status': 'PASS' if document['id'] not in ids and remaining <= ids else 'FAIL'})
    receipt = {'scope': 'real REST single Word deletion; restore/browser/MCP/Wiki not yet accepted',
               'source_sha': sha, 'checks': checks,
               'status': 'PASS' if all(row['status'] == 'PASS' for row in checks) else 'FAIL'}
    destination = ROOT / 'docs/development/knowledge-asset-protection/evidence/rest-delete.json'
    destination.write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf8')
    print(json.dumps(receipt))


def restore(state, sha):
    session = client(state)
    asset_runtime(session, state, sha)
    document = state['asset_documents']['asset-p0-original.docx']
    request = {'record_ids': [row['record_id'] for row in state['trash_records']],
               'operation_id': state.setdefault('restore_operation', uuid.uuid4().hex)}
    save(state)
    response = call(session, state, 'POST', '/api/v1/knowledge-assets/restore', json=request)
    current = call(session, state, 'GET', '/api/v1/knowledge/' + document['id'])['data']
    download = session.get(state['base_url'] + '/api/v1/knowledge/' + document['id'] + '/download', timeout=30)
    digest = hashlib.sha256(download.content).hexdigest()
    checks = []
    for field in ['id', 'tenant_id', 'knowledge_base_id', 'created_at', 'folder_path',
                  'file_hash', 'file_size', 'file_name', 'metadata', 'custom_metadata', 'tags']:
        checks.append({'check': 'original ' + field,
                       'status': 'PASS' if current.get(field) == document['before_trash'].get(field) else 'FAIL'})
    checks.append({'check': 'original download bytes',
                   'status': 'PASS' if download.status_code == 200 and digest == document['sha256'] else 'FAIL'})
    checks.append({'check': 'finished restore is active',
                   'status': 'PASS' if all(row['state'] == 'active' for row in response['data']['records']) else 'FAIL'})
    chunks = call(session, state, 'GET', '/api/v1/chunks/' + document['id'] + '?page_size=100')['data']
    checks.append({'check': 'retained original Chunk IDs',
                   'status': 'PASS' if {row['id'] for row in chunks} == {row['id'] for row in document['baseline_chunks']} else 'FAIL'})
    document['after_restore'] = current
    document['after_restore_sha256'] = digest
    save(state)
    receipt = {'scope': 'real REST single Word restore; not complete P0 acceptance', 'source_sha': sha,
               'upload_sha256': document['sha256'], 'restored_download_sha256': digest, 'checks': checks,
               'status': 'PASS' if all(row['status'] == 'PASS' for row in checks) else 'FAIL'}
    destination = ROOT / 'docs/development/knowledge-asset-protection/evidence/rest-restore.json'
    destination.write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf8')
    print(json.dumps(receipt))


def physical_retention(state, sha):
    """Check retained bytes directly; ordinary reads must remain denied."""
    from knowledge_asset_resource_probe import probe

    session = client(state)
    asset_runtime(session, state, sha)
    scenario = state.setdefault('physical_retention', {
        'source_sha': sha, 'trash_operation': uuid.uuid4().hex, 'restore_operation': uuid.uuid4().hex,
    })
    assert scenario['source_sha'] == sha
    if 'before' not in scenario:
        scenario['before'] = probe(state, sha)
        save(state)
    expected = {row['id']: row for row in state['asset_documents'].values()}
    assert {r['knowledge_id'] for r in scenario['before']['resources']} == set(expected)
    if 'records' not in scenario:
        response = call(session, state, 'POST', '/api/v1/knowledge-assets/trash',
                        json={'ids': list(expected), 'operation_id': scenario['trash_operation']})
        scenario['records'] = response['data']['records']
        save(state)
    if 'during' not in scenario:
        scenario['during'] = probe(state, sha)
        scenario['ordinary_read_statuses'] = {
            knowledge_id: session.get(state['base_url'] + '/api/v1/knowledge/' + knowledge_id + '/download',
                                      timeout=30).status_code for knowledge_id in expected
        }
        save(state)
    response = call(session, state, 'POST', '/api/v1/knowledge-assets/restore', json={
        'record_ids': [row['record_id'] for row in scenario['records']],
        'operation_id': scenario['restore_operation'],
    })
    assert all(row['state'] == 'active' for row in response['data']['records'])
    scenario['after'] = probe(state, sha)
    save(state)
    phases = {name: scenario[name]['resources'] for name in ['before', 'during', 'after']}
    checks = [
        {'check': 'exact original resource IDs, binding, backend, Hash and size retained through trash/restore',
         'status': 'PASS' if phases['before'] == phases['during'] == phases['after'] else 'FAIL'},
        {'check': 'ordinary downloads denied while assets retained', 'status': 'PASS' if
         all(code in [403, 404, 410] for code in scenario['ordinary_read_statuses'].values()) else 'FAIL'},
        {'check': 'source file Hash matches original uploads', 'status': 'PASS' if
         all(row['status'] == 'PASS' and row.get('sha256') == expected[row['knowledge_id']]['sha256']
             for row in phases['before'] if row['relation'] == 'source_file') else 'FAIL'},
    ]
    receipt = {'source_sha': sha, 'scope': 'operator read-only physical-byte probe of new acceptance fixtures only',
               'status': 'PASS' if all(row['status'] == 'PASS' for row in checks) else 'FAIL',
               'checks': checks, 'phases': phases, 'separate_attachments': 'NOT_RUN'}
    destination = ROOT / 'docs/development/knowledge-asset-protection/evidence/physical-resource-retention.json'
    destination.write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf8')
    print(json.dumps({'status': receipt['status'], 'checks': checks, 'resource_count': len(phases['before'])}))


def batch_formats(state, sha):
    """Exercise only the existing, newly created non-Word acceptance fixtures."""
    session = client(state)
    asset_runtime(session, state, sha)
    names = ['asset-p0-original.pdf', 'asset-p0-original.xlsx', 'asset-p0-original.md']
    scenario = state.setdefault('batch_formats', {
        'trash_operation': uuid.uuid4().hex, 'restore_operation': uuid.uuid4().hex,
        'source_sha': sha, 'before': {}, 'checks': [],
    })
    assert scenario['source_sha'] == sha, 'resume against the same source version'
    save(state)
    checks = scenario['checks']
    ids = [state['asset_documents'][name]['id'] for name in names]
    if not scenario.get('records'):
        for name in names:
            document = state['asset_documents'][name]
            current = call(session, state, 'GET', '/api/v1/knowledge/' + document['id'])['data']
            assert current['parse_status'] == 'completed'
            scenario['before'][name] = current
        save(state)
        request = {'ids': ids, 'operation_id': scenario['trash_operation']}
        response = call(session, state, 'POST', '/api/v1/knowledge-assets/trash', json=request)
        scenario['records'] = response['data']['records']
        save(state)
        assert {row['knowledge_id'] for row in scenario['records']} == set(ids)
        replay = call(session, state, 'POST', '/api/v1/knowledge-assets/trash', json=request)
        checks.append({'check': 'batch delete idempotence',
                       'status': 'PASS' if replay['data']['records'] == scenario['records'] else 'FAIL'})
        for name in names:
            document = state['asset_documents'][name]
            for route in ['/api/v1/knowledge/' + document['id'],
                          '/api/v1/knowledge/' + document['id'] + '/download',
                          '/api/v1/chunks/' + document['id'],
                          '/api/v1/chunks/by-id/' + document['baseline_chunks'][0]['id']]:
                response = session.get(state['base_url'] + route, timeout=30)
                checks.append({'file': name, 'check': route, 'http_status': response.status_code,
                               'status': 'PASS' if response.status_code in [403, 404, 410] else 'FAIL'})
        for mode in ['bm25', 'vector', 'hybrid']:
            response = call(session, state, 'POST',
                '/api/v1/knowledge-bases/' + state['asset_kb_id'] + '/hybrid-search',
                json={'query_text': state['probe_marker'], 'match_count': 20,
                      'vector_threshold': 0, 'keyword_threshold': 0,
                      'disable_vector_match': mode == 'bm25', 'disable_keywords_match': mode == 'vector'})
            found = {row['knowledge_id'] for row in response['data']}
            checks.append({'check': mode + ' batch isolation and unaffected Word recall',
                           'status': 'PASS' if not found.intersection(ids) and
                           state['asset_documents']['asset-p0-original.docx']['id'] in found else 'FAIL'})
        scenario['deletion_verified'] = True
        save(state)
    assert scenario.get('deletion_verified'), 'inspect incomplete delete verification before restoring'
    request = {'record_ids': [row['record_id'] for row in scenario['records']],
               'operation_id': scenario['restore_operation']}
    response = call(session, state, 'POST', '/api/v1/knowledge-assets/restore', json=request)
    checks.append({'check': 'batch restore completed', 'status': 'PASS' if
                   len(response['data']['records']) == 3 and
                   all(row['state'] == 'active' for row in response['data']['records']) else 'FAIL'})
    hashes = []
    for name in names:
        document = state['asset_documents'][name]
        current = call(session, state, 'GET', '/api/v1/knowledge/' + document['id'])['data']
        previous = scenario['before'][name]
        fields = ['id', 'tenant_id', 'knowledge_base_id', 'created_at', 'folder_path',
                  'file_hash', 'file_size', 'file_name', 'metadata', 'custom_metadata', 'tags']
        checks.append({'file': name, 'check': 'original identity, submitter metadata, folder and tags',
                       'status': 'PASS' if all(current.get(f) == previous.get(f) for f in fields) else 'FAIL'})
        download = session.get(state['base_url'] + '/api/v1/knowledge/' + document['id'] + '/download', timeout=30)
        digest = hashlib.sha256(download.content).hexdigest()
        hashes.append({'file': name, 'knowledge_id': document['id'], 'upload_sha256': document['sha256'],
                       'restored_sha256': digest, 'status': 'PASS' if download.status_code == 200 and
                       digest == document['sha256'] else 'FAIL'})
        chunks = call(session, state, 'GET', '/api/v1/chunks/' + document['id'] + '?page_size=100')['data']
        checks.append({'file': name, 'check': 'original Chunk IDs', 'status': 'PASS' if
                       {r['id'] for r in chunks} == {r['id'] for r in document['baseline_chunks']} else 'FAIL'})
    save(state)
    receipt = {'source_sha': sha, 'scope': 'real REST batch PDF/XLSX/Markdown delete and original-location restore',
               'status': 'PASS' if all(row['status'] == 'PASS' for row in checks + hashes) else 'FAIL',
               'checks': checks, 'hashes': hashes,
               'physical_bytes_while_trashed': 'NOT_RUN', 'attachment_bytes': 'NOT_RUN'}
    destination = ROOT / 'docs/development/knowledge-asset-protection/evidence/rest-batch-formats.json'
    destination.write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf8')
    print(json.dumps(receipt))


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('action', choices=['seed', 'status', 'baseline', 'trash', 'restore',
                                         'batch-formats', 'physical-retention'])
    parser.add_argument('--source-sha', default='')
    arguments = parser.parse_args()
    stored = json.loads(crypto.crypt(PRIVATE.read_bytes(), False))
    if arguments.action == 'seed':
        seed(stored)
    elif arguments.action == 'baseline':
        baseline(stored)
    elif arguments.action == 'trash':
        trash(stored, arguments.source_sha)
    elif arguments.action == 'restore':
        restore(stored, arguments.source_sha)
    elif arguments.action == 'batch-formats':
        batch_formats(stored, arguments.source_sha)
    elif arguments.action == 'physical-retention':
        physical_retention(stored, arguments.source_sha)
    else:
        status(stored)
