"""Real Go SDK against the existing readonly test TLS gateway via pinned SSH.

The forward binds loopback only and targets only the test host's loopback proxy.
TLS uses the dedicated test CA with hostname and expiry verification enabled.
"""
import argparse
import hashlib
import json
import os
import select
import socketserver
import subprocess
import threading
import uuid

import urllib3

import knowledge_asset_acceptance as acceptance
import upstream_v091_test_host as host


def run(state, sha):
    acceptance.asset_runtime(acceptance.client(state), state, sha)
    directory = acceptance.ROOT / 'docs/development/knowledge-asset-protection/evidence'
    ca = directory / 'local/asset-test-ca.pem'
    renewal = json.loads((directory / 'test-tls-renewal.json').read_text(encoding='utf8'))
    assert renewal['status'] == 'PASS' and renewal['server_name'] == 'knowhub.ruijie.com.cn'
    assert hashlib.sha256(ca.read_bytes()).hexdigest() == renewal['ca_sha256']
    command = {'tool': 'add_document', 'arguments': {
        'knowledge_base_id': state['asset_kb_id'], 'title': 'Readonly gateway negative test',
        'content': 'Synthetic acceptance: this write must be rejected at the readonly gateway.',
        'idempotency_key': uuid.uuid4().hex,
    }}
    commands = [{}, {'tool': 'search_knowledge', 'arguments': {
        'query': state['probe_marker'], 'mode': 'keyword', 'limit': 30,
        'knowledge_base_ids': [state['asset_kb_id']],
    }}, {'tool': 'read_document', 'arguments': {
        'knowledge_id': state['asset_documents']['asset-p0-original.docx']['id'],
    }}, command]
    with host.connect() as ssh:
        transport = ssh.get_transport()

        class Forward(socketserver.BaseRequestHandler):
            def handle(self):
                channel = transport.open_channel('direct-tcpip', ('127.0.0.1', 28443), self.client_address)
                try:
                    while True:
                        ready, _, _ = select.select([self.request, channel], [], [], 15)
                        for source in ready:
                            data = source.recv(65536)
                            if not data:
                                return
                            target = channel if source is self.request else self.request
                            target.sendall(data)
                except OSError:
                    # The SDK may reset a pooled connection after the gateway
                    # rejects the deliberate write request. Close this channel.
                    return
                finally:
                    channel.close()

        class Server(socketserver.ThreadingTCPServer):
            allow_reuse_address = False
            daemon_threads = True

        server = Server(('127.0.0.1', 38443), Forward)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            env = os.environ.copy()
            env.update(KNOWHUB_ASSET_MCP_URL='https://127.0.0.1:38443/api/v1/mcp/personal',
                       KNOWHUB_ASSET_MCP_TOKEN=state['asset_mcp_key']['token'],
                       KNOWHUB_ASSET_MCP_TEST_CA=str(ca.resolve()))
            executable = directory / 'local/asset-mcp-client-tls.exe'
            result = subprocess.run([str(executable.resolve())], env=env,
                input=''.join(json.dumps(row) + '\n' for row in commands).encode(),
                stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=240)
            partial = [json.loads(line) for line in result.stdout.splitlines()]
            expected_rejection = result.returncode != 0 and partial and partial[0]['kind'] == 'initialized' and \
                len([r for r in partial if r.get('kind') == 'result']) == 3 and \
                b'status 400: invalid personal MCP request' in result.stderr
            if result.returncode and not expected_rejection:
                pool = urllib3.HTTPSConnectionPool('127.0.0.1', port=38443,
                    cert_reqs='CERT_REQUIRED', ca_certs=str(ca.resolve()),
                    assert_hostname='knowhub.ruijie.com.cn', server_hostname='knowhub.ruijie.com.cn')
                try:
                    response = pool.request('POST', '/api/v1/mcp/personal', timeout=20,
                        body=json.dumps({'jsonrpc': '2.0', 'id': 1, 'method': 'initialize', 'params': {
                            'protocolVersion': '2025-11-25', 'capabilities': {},
                            'clientInfo': {'name': 'asset-readonly-diagnostic', 'version': '1'},
                        }}).encode(), headers={'Authorization': 'Bearer ' + state['asset_mcp_key']['token'],
                        'Content-Type': 'application/json', 'Accept': 'application/json, text/event-stream',
                        'Host': 'knowhub.ruijie.com.cn'})
                    state['readonly_mcp_initialize_diagnostic'] = {
                        'http_status': response.status, 'body': response.data.decode('utf8', 'replace'),
                    }
                    acceptance.save(state)
                    print('verified_tls_initialize_http_status', response.status)
                finally:
                    pool.close()
        finally:
            server.shutdown()
            server.server_close()
            thread.join(timeout=2)
    rows = [json.loads(line) for line in result.stdout.splitlines()]
    state['readonly_mcp_sdk'] = {'exit_code': result.returncode, 'rows': rows,
                                 'stderr': result.stderr.decode('utf8', 'replace')}
    acceptance.save(state)
    checks = [{'check': 'Go SDK verified TLS initialization',
               'status': 'PASS' if rows and rows[0]['kind'] == 'initialized' else 'FAIL'}]
    results = [row for row in rows if row.get('kind') == 'result']
    if results:
        names = [tool['name'] for tool in results[0]['result'].get('tools', [])]
        forbidden = ['add_document', 'upload_document', 'delete_document', 'purge', 'empty_trash']
        checks.append({'check': 'readonly tool discovery excludes content mutation and purge',
                       'status': 'PASS' if names and not any(name in names for name in forbidden) else 'FAIL',
                       'tools': names})
    for row in results[1:]:
        payload = row['result']
        text = '\n'.join(block.get('text', '') for block in payload.get('content', []))
        if row['tool'] == 'search_knowledge':
            parsed = json.loads(text)
            present = {v['id'] for v in state['asset_documents'].values() if v['id'] in text}
            checks.append({'check': 'real readonly retrieval preserves all four active fixtures',
                           'status': 'PASS' if not payload.get('isError') and len(present) == 4 and
                           parsed.get('status') == 'complete' else 'FAIL'})
        elif row['tool'] == 'read_document':
            checks.append({'check': 'real readonly document read', 'status': 'PASS' if
                           not payload.get('isError') and state['probe_marker'] in text else 'FAIL'})
        elif row['tool'] == 'add_document':
            checks.append({'check': 'write-capable Personal Key cannot add through readonly gateway',
                           'status': 'PASS' if payload.get('isError') else 'FAIL'})
    if expected_rejection:
        checks.append({'check': 'write-capable Personal Key cannot add through readonly gateway',
                       'status': 'PASS', 'http_status': 400})
    receipt = {'source_sha': sha, 'scope': 'real Go SDK, pinned SSH forward, unchanged readonly 8443 test proxy',
               'status': 'PASS' if len(checks) == 5 and all(c['status'] == 'PASS' for c in checks) else 'FAIL',
               'checks': checks, 'ca_sha256': renewal['ca_sha256'],
               'client_binary_sha256': hashlib.sha256(executable.read_bytes()).hexdigest(),
               'sdk_exit_code': result.returncode, 'expected_negative_test_exit': bool(expected_rejection),
               'tls_verification': 'dedicated test CA, existing exact Host/SNI, valid expiry; no verification bypass'}
    (directory / 'mcp-8443-readonly.json').write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf8')
    print(json.dumps(receipt))
    if result.returncode and not expected_rejection:
        print(result.stderr.decode('utf8', 'replace')[-1200:].replace(state['asset_mcp_key']['token'], '[redacted]'))


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--source-sha', required=True)
    args = parser.parse_args()
    stored = json.loads(acceptance.crypto.crypt(acceptance.PRIVATE.read_bytes(), False))
    run(stored, args.source_sha)
