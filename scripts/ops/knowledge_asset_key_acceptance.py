"""Revoke a newly created scoped Personal Key during a real Go SDK session."""
import argparse
import hashlib
import json
import os
import queue
import subprocess
import threading
import time
import uuid

import knowledge_asset_acceptance as acceptance


def run(state, sha):
    admin = acceptance.client(state)
    acceptance.asset_runtime(admin, state, sha)
    body = {
        'name': 'Asset P0 live revocation ' + uuid.uuid4().hex[:10],
        'capabilities': ['retrieve'], 'expires_at_unix': int(time.time()) + 3600,
        'tenant_scopes': [{'tenant_id': 10031, 'kb_scope_mode': 'selected', 'knowledge_bases': [{
            'knowledge_base_id': state['asset_kb_id'], 'source_type': 'owned',
        }]}],
    }
    created = acceptance.call(admin, state, 'POST', '/api/v1/mcp-api-keys', json=body)['data']
    assert created['id'] != state['asset_mcp_key']['id'] and created['token']
    scenario = {'key': created, 'raw': []}
    state.setdefault('key_revocation_runs', []).append(scenario)
    acceptance.save(state)
    checks = []
    directory = acceptance.ROOT / 'docs/development/knowledge-asset-protection/evidence'
    executable = directory / 'local/asset-mcp-client-tls.exe'
    env = dict(os.environ, KNOWHUB_ASSET_MCP_URL=state['base_url'] + '/api/v1/mcp/personal',
               KNOWHUB_ASSET_MCP_TOKEN=created['token'])
    process = None
    revoked = False
    try:
        process = subprocess.Popen([str(executable.resolve())], env=env, stdin=subprocess.PIPE,
            stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        output = queue.Queue()

        def drain():
            for line in process.stdout:
                output.put(json.loads(line))
            output.put(None)

        thread = threading.Thread(target=drain, daemon=True)
        thread.start()

        def receive():
            row = output.get(timeout=45)
            assert row is not None, 'SDK exited before the expected successful response'
            scenario['raw'].append(row)
            acceptance.save(state)
            return row

        def send(tool, arguments):
            process.stdin.write((json.dumps({'tool': tool, 'arguments': arguments}) + '\n').encode())
            process.stdin.flush()

        initialized = receive()
        checks.append({'check': 'fresh scoped Personal Key initializes real Go SDK',
                       'status': 'PASS' if initialized['kind'] == 'initialized' else 'FAIL'})
        send('read_document', {'knowledge_id': state['private_asset_scenario']['document_id']})
        private = receive()
        checks.append({'check': 'system-admin-owned scoped key cannot read a private asset',
                       'status': 'PASS' if private['result'].get('isError') else 'FAIL'})
        send('read_document', {'knowledge_id': state['asset_documents']['asset-p0-original.docx']['id']})
        public = receive()
        text = '\n'.join(block.get('text', '') for block in public['result'].get('content', []))
        checks.append({'check': 'same SDK session reads authorized ordinary knowledge',
                       'status': 'PASS' if not public['result'].get('isError') and
                       state['probe_marker'] in text else 'FAIL'})
        acceptance.call(admin, state, 'DELETE', '/api/v1/mcp-api-keys/' + str(created['id']))
        revoked = True
        scenario['revoked'] = True
        acceptance.save(state)
        send('read_document', {'knowledge_id': state['asset_documents']['asset-p0-original.docx']['id']})
        process.stdin.close()
        exit_code = process.wait(timeout=45)
        thread.join(timeout=2)
        stderr = process.stderr.read().decode('utf8', 'replace')
        scenario['after_revoke'] = {'exit_code': exit_code, 'stderr': stderr}
        acceptance.save(state)
        rejected = admin.post(state['base_url'] + '/api/v1/mcp/personal', timeout=30,
            headers={'Authorization': 'Bearer ' + created['token'],
                     'Accept': 'application/json, text/event-stream'},
            json={'jsonrpc': '2.0', 'id': 1, 'method': 'initialize', 'params': {
                'protocolVersion': '2025-11-25', 'capabilities': {},
                'clientInfo': {'name': 'asset-revocation-http-probe', 'version': '1'},
            }})
        denied = rejected.status_code == 401
        def sdk_denied(error):
            # The pinned SDK translates an HTTP 401 into this transport error.
            return denied and error.strip() == 'transport error: authorization required'
        checks.append({'check': 'revoked key loses access in the already initialized SDK session',
                       'status': 'PASS' if exit_code != 0 and sdk_denied(stderr) and
                       len(scenario['raw']) == 3 else 'FAIL', 'sdk_exit_code': exit_code,
                       'independent_http_status': rejected.status_code})
        fresh = subprocess.run([str(executable.resolve())], env=env, input=b'',
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=45)
        scenario['fresh_after_revoke'] = {'exit_code': fresh.returncode,
            'stdout': fresh.stdout.decode('utf8', 'replace'), 'stderr': fresh.stderr.decode('utf8', 'replace')}
        acceptance.save(state)
        checks.append({'check': 'revoked key cannot initialize a fresh SDK session', 'status': 'PASS' if
                       fresh.returncode != 0 and sdk_denied(fresh.stderr.decode('utf8', 'replace')) and
                       not fresh.stdout else 'FAIL', 'independent_http_status': rejected.status_code})
    finally:
        if process is not None:
            if process.poll() is None:
                process.kill()
                process.wait(timeout=10)
            for stream in [process.stdin, process.stdout, process.stderr]:
                if stream and not stream.closed:
                    stream.close()
        if not revoked:
            # Revoke only this newly created test key, even if an assertion failed.
            acceptance.call(admin, state, 'DELETE', '/api/v1/mcp-api-keys/' + str(created['id']))
            scenario['revoked_on_failure'] = True
            acceptance.save(state)
    receipt = {'source_sha': sha, 'scope': 'real Go SDK scoped key, private denial and live revocation',
               'status': 'PASS' if len(checks) == 5 and all(c['status'] == 'PASS' for c in checks) else 'FAIL',
               'checks': checks, 'created_and_revoked_key_id': created['id'],
               'client_binary_sha256': hashlib.sha256(executable.read_bytes()).hexdigest(),
               'existing_acceptance_key_changed': False}
    (directory / 'mcp-key-revocation.json').write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf8')
    print(json.dumps(receipt))
    return receipt['status']


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--source-sha', required=True)
    arguments = parser.parse_args()
    state = json.loads(acceptance.crypto.crypt(acceptance.PRIVATE.read_bytes(), False))
    raise SystemExit(0 if run(state, arguments.source_sha) == 'PASS' else 1)
