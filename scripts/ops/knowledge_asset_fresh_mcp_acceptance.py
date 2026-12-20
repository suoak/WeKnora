"""Read the source-pinned fresh cohort through a real Go MCP SDK client.

Creates a dedicated minimum-scope fixture key if needed; no lifecycle writes.
Synthetic response payloads remain encrypted; public receipts contain checks.
"""
import argparse
import hashlib
import json
import os
import subprocess
import time
import uuid

import knowledge_asset_acceptance as acceptance


def run(sha, phase):
    state = json.loads(acceptance.crypto.crypt(acceptance.PRIVATE.read_bytes(), False))
    acceptance.asset_runtime(acceptance.client(state), state, sha)
    cohort = state['fresh_upload_scenarios'][sha]
    if not cohort.get('mcp_key'):
        # Create an independent, narrowly scoped synthetic acceptance key.
        # Existing fixed keys intentionally cannot access a newly created KB.
        cohort['mcp_key'] = acceptance.call(acceptance.client(state), state, 'POST', '/api/v1/mcp-api-keys', json={
            'name': 'Asset P0 fresh cohort ' + uuid.uuid4().hex[:10],
            'capabilities': ['retrieve'], 'personal_scope_mode': 'fixed',
            'expires_at_unix': int(time.time()) + 3600,
            'tenant_scopes': [{'tenant_id': 10031, 'kb_scope_mode': 'selected', 'knowledge_bases': [{
                'knowledge_base_id': cohort['asset_kb_id'], 'source_type': 'owned',
            }]}],
        })['data']
        acceptance.save(state)
    documents = cohort['asset_documents']
    word_id = documents['asset-p0-original.docx']['id']
    expected = {row['id'] for row in documents.values()}
    if phase == 'trashed':
        assert cohort.get('trash_records') and not documents['asset-p0-original.docx'].get('after_restore')
        expected.remove(word_id)
    else:
        assert documents['asset-p0-original.docx'].get('after_restore')
    commands = []
    for mode in ['keyword', 'semantic', 'hybrid']:
        commands.append({'tool': 'search_knowledge', 'arguments': {
            'query': cohort['probe_marker'], 'mode': mode, 'limit': 30,
            'knowledge_base_ids': [cohort['asset_kb_id']],
        }})
    commands.extend([
        {'tool': 'grep_chunks', 'arguments': {
            'query': cohort['probe_marker'], 'limit': 30,
            'knowledge_base_ids': [cohort['asset_kb_id']],
        }},
        {'tool': 'read_document', 'arguments': {'knowledge_id': word_id}},
    ])
    directory = acceptance.ROOT / 'docs/development/knowledge-asset-protection/evidence'
    executable = directory / 'local/asset-mcp-client-tls.exe'
    env = dict(os.environ, KNOWHUB_ASSET_MCP_URL=state['base_url'] + '/api/v1/mcp/personal',
               KNOWHUB_ASSET_MCP_TOKEN=cohort['mcp_key']['token'])
    result = subprocess.run([str(executable.resolve())], env=env,
                            input=''.join(json.dumps(row) + '\n' for row in commands).encode(),
                            stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=180)
    rows = [json.loads(line) for line in result.stdout.splitlines()]
    results = [row for row in rows if row.get('kind') == 'result']
    checks = [{'check': 'real Go SDK initialized and completed all five tools',
               'status': 'PASS' if result.returncode == 0 and rows and
               rows[0]['kind'] == 'initialized' and len(results) == len(commands) else 'FAIL'}]
    for command, row in zip(commands, results):
        payload = row['result']
        text = '\n'.join(block.get('text', '') for block in payload.get('content', []))
        if command['tool'] == 'read_document':
            valid = bool(payload.get('isError')) if phase == 'trashed' else (
                not payload.get('isError') and cohort['probe_marker'] in text)
            name = phase + ' document ID direct read'
        else:
            found = {document['id'] for document in documents.values() if document['id'] in text}
            valid = not payload.get('isError') and expected <= found
            if phase == 'trashed':
                valid = valid and word_id not in found
            # Check the actual structured completeness fields, not just ID absence.
            parsed = json.loads(text)
            valid = valid and isinstance(parsed, dict) and parsed.get('status') == 'complete'
            name = command['tool'] + ' ' + command['arguments'].get('mode', '') + ' full active cohort recall'
        checks.append({'check': name, 'status': 'PASS' if valid else 'FAIL'})
    receipt = {'source_sha': sha, 'phase': phase,
               'scope': 'real Go SDK over actual test Personal MCP; explicit fresh cohort',
               'status': 'PASS' if len(checks) == 6 and all(c['status'] == 'PASS' for c in checks) else 'FAIL',
               'checks': checks, 'client_sha256': hashlib.sha256(executable.read_bytes()).hexdigest(),
               'sdk_exit_code': result.returncode, 'codex_client': 'NOT_RUN', 'tls_8443': 'NOT_RUN'}
    cohort.setdefault('mcp_acceptance', {})[phase] = {
        'rows': rows, 'stderr': result.stderr.decode('utf8', 'replace'), 'receipt': receipt,
    }
    acceptance.save(state)
    destination = directory / ('fresh-upload-' + sha[:9] + '-mcp-' + phase + '.json')
    if destination.exists():
        prior = json.loads(destination.read_text(encoding='utf8'))
        if prior['status'] != 'PASS':
            number = 1
            while destination.with_name(destination.stem + '-attempt-' + str(number) + '.json').exists():
                number += 1
            destination.with_name(destination.stem + '-attempt-' + str(number) + '.json').write_bytes(
                destination.read_bytes())
    destination.write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf8')
    print(json.dumps(receipt))
    return receipt['status']


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--source-sha', required=True)
    parser.add_argument('--phase', required=True, choices=['trashed', 'restored'])
    args = parser.parse_args()
    raise SystemExit(0 if run(args.source_sha, args.phase) == 'PASS' else 1)
