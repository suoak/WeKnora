import hashlib
import json
import os
import subprocess
import sys
import time
import uuid

sys.path.insert(0, 'scripts/ops')
import knowledge_asset_acceptance as acceptance

sha, action = sys.argv[1:3]
assert action in ['create', 'verify']
state = json.loads(acceptance.crypto.crypt(acceptance.PRIVATE.read_bytes(), False))
session = acceptance.client(state)
acceptance.asset_runtime(session, state, sha)
cohort = state['fresh_upload_scenarios'][sha]
write = cohort.setdefault('write_acceptance', {'operation': uuid.uuid4().hex,
                                              'marker': 'mcpassetadd' + uuid.uuid4().hex[:12]})
acceptance.save(state)
if 'write_key' not in cohort:
    cohort['write_key'] = acceptance.call(session, state, 'POST', '/api/v1/mcp-api-keys', json={
        'name': 'Asset P0 scoped add ' + uuid.uuid4().hex[:8], 'capabilities': ['retrieve', 'add_content'],
        'personal_scope_mode': 'fixed', 'expires_at_unix': int(time.time()) + 3600,
        'tenant_scopes': [{'tenant_id': 10031, 'kb_scope_mode': 'selected', 'knowledge_bases': [{
            'knowledge_base_id': cohort['asset_kb_id'], 'source_type': 'owned',
        }]}],
    })['data']
    acceptance.save(state)
command = {'tool': 'add_document', 'arguments': {
    'knowledge_base_id': cohort['asset_kb_id'], 'title': 'Asset P0 MCP creation ' + write['marker'],
    'content': '# MCP asset creation\n\n' + write['marker'] + '\n\nSynthetic organization asset.\n',
    'idempotency_key': write['operation'],
}}
if action == 'create':
    commands = [{}, {'tool': 'list_writable_knowledge_bases', 'arguments': {}}, command, command]
else:
    assert write.get('document_id'), 'creation must return its original document ID first'
    commands = [{'tool': 'get_document_processing_status', 'arguments': {'document_id': write['document_id']}},
                {'tool': 'read_document', 'arguments': {'knowledge_id': write['document_id']}},
                {'tool': 'search_knowledge', 'arguments': {'query': write['marker'], 'mode': 'hybrid', 'limit': 20,
                                                          'knowledge_base_ids': [cohort['asset_kb_id']]}}]
directory = acceptance.ROOT / 'docs/development/knowledge-asset-protection/evidence'
executable = directory / 'local/asset-mcp-client-tls.exe'
environment = dict(os.environ, KNOWHUB_ASSET_MCP_URL=state['base_url'] + '/api/v1/mcp/personal',
                   KNOWHUB_ASSET_MCP_TOKEN=cohort['write_key']['token'])
result = subprocess.run([str(executable.resolve())], env=environment, capture_output=True,
                        input=''.join(json.dumps(row) + '\n' for row in commands).encode(), timeout=180)
rows = [json.loads(line) for line in result.stdout.splitlines()]
write.setdefault('runs', {})[action] = {'rows': rows, 'stderr': result.stderr.decode('utf8', 'replace'),
                                      'exit_code': result.returncode}
acceptance.save(state)
outputs = [row for row in rows if row.get('kind') == 'result']
checks = [{'check': 'actual Go SDK initialized and completed requested tools',
           'status': 'PASS' if result.returncode == 0 and rows and rows[0]['kind'] == 'initialized'
           and len(outputs) == len(commands) else 'FAIL'}]
def text(row):
    return '\n'.join(block.get('text', '') for block in row['result'].get('content', []))
if action == 'create' and len(outputs) == 4:
    names = {tool['name'] for tool in outputs[0]['result'].get('tools', [])}
    checks.append({'check': 'external Personal MCP exposes creation without permanent destruction tools',
                   'status': 'PASS' if {'add_document', 'upload_document'} <= names and
                   not names.intersection({'delete_document', 'purge', 'empty_trash'}) else 'FAIL'})
    writable = json.loads(text(outputs[1]))
    checks.append({'check': 'writable selection includes only the authorized new KB',
                   'status': 'PASS' if not outputs[1]['result'].get('isError') and
                   isinstance(writable, list) and {row['knowledge_base_id'] for row in writable} ==
                   {cohort['asset_kb_id']} else 'FAIL'})
    identifiers = [json.loads(text(row)).get('document_id') for row in outputs[2:]]
    accepted = all(not row['result'].get('isError') for row in outputs[2:])
    checks.append({'check': 'ordinary MCP creation has no approval and identical retry returns original ID',
                   'status': 'PASS' if accepted and all(identifiers) and len(set(identifiers)) == 1 else 'FAIL'})
    if accepted and all(identifiers) and len(set(identifiers)) == 1:
        write['document_id'] = identifiers[0]
        acceptance.save(state)
elif action == 'verify' and len(outputs) == 3:
    status = json.loads(text(outputs[0]))
    checks.append({'check': 'MCP processing reaches completed',
                   'status': 'PASS' if not outputs[0]['result'].get('isError') and
                   status.get('parse_status') == 'completed' else 'NOT_RUN'})
    checks.append({'check': 'created document body is readable by its actual Key owner',
                   'status': 'PASS' if not outputs[1]['result'].get('isError') and
                   write['marker'] in text(outputs[1]) else 'FAIL'})
    search = json.loads(text(outputs[2]))
    checks.append({'check': 'created content enters normal complete hybrid retrieval',
                   'status': 'PASS' if not outputs[2]['result'].get('isError') and
                   search.get('status') == 'complete' and write['document_id'] in text(outputs[2]) else 'FAIL'})
receipt = {'source_sha': sha, 'action': action, 'document_id': write.get('document_id'),
           'scope': 'real Go SDK external Personal MCP minimum-scope creation and idempotent retry',
           'status': 'PASS' if len(checks) == 4 and all(row['status'] == 'PASS' for row in checks) else 'PARTIAL',
           'checks': checks, 'client_sha256': hashlib.sha256(executable.read_bytes()).hexdigest()}
if any(row['status'] == 'FAIL' for row in checks):
    receipt['status'] = 'FAIL'
(directory / ('fresh-mcp-write-' + sha[:9] + '-' + action + '.json')).write_text(
    json.dumps(receipt, indent=2) + '\n', encoding='utf8')
print(json.dumps(receipt))
