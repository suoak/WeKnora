"""Exercise real private asset isolation without starting OAuth or changing app policy."""
import argparse
import hashlib
import io
import json
import time
import uuid

import knowledge_asset_acceptance as acceptance
from knowledge_asset_permission_acceptance import session_for


def seed(state, sha):
    admin = acceptance.client(state)
    acceptance.asset_runtime(admin, state, sha)
    owner = session_for(state, state['asset_permission_users']['admin'])
    scenario = state.setdefault('private_asset_scenario', {
        'marker': 'privateasset' + uuid.uuid4().hex[:12],
    })
    scenario['last_runtime_sha'] = sha
    acceptance.save(state)
    if not scenario.get('kb_id'):
        response = acceptance.call(owner, state, 'POST', '/api/v1/me/feishu/private-knowledge-base',
                                   json={'name': 'Asset private acceptance ' + scenario['marker']})
        scenario['kb_id'] = response['id']
        acceptance.save(state)
    if not scenario.get('configured'):
        original = acceptance.call(owner, state, 'GET', '/api/v1/knowledge-bases/' + state['asset_kb_id'])['data']
        configuration = {name: original[name] for name in [
            'embedding_model_id', 'summary_model_id', 'rerank_model_id', 'chunking_config', 'indexing_strategy',
        ] if name in original}
        configuration.update({'name': 'Asset private acceptance ' + scenario['marker'], 'type': 'document'})
        acceptance.call(owner, state, 'PUT', '/api/v1/knowledge-bases/' + scenario['kb_id'], json=configuration)
        scenario['configured'] = True
        acceptance.save(state)
    if not scenario.get('document_id'):
        body = ('# Private source\n\n' + scenario['marker'] + ' sensitive synthetic acceptance content.\n').encode()
        scenario['sha256'] = hashlib.sha256(body).hexdigest()
        acceptance.save(state)
        response = acceptance.call(owner, state, 'POST',
            '/api/v1/knowledge-bases/' + scenario['kb_id'] + '/knowledge/file',
            files={'file': ('asset-sensitive-' + scenario['marker'] + '.md', io.BytesIO(body), 'text/markdown')})
        scenario['document_id'] = response['data']['id']
        acceptance.save(state)
    for _ in range(20):
        current = acceptance.call(owner, state, 'GET', '/api/v1/knowledge/' + scenario['document_id'])['data']
        scenario['latest'] = current
        acceptance.save(state)
        if current['parse_status'] in ['completed', 'failed']:
            break
        time.sleep(2)
    print(json.dumps({'knowledge_id': scenario['document_id'], 'parse_status': current['parse_status'],
                      'scope': 'actual private fixture setup; no OAuth flow or production callback changes'}))


def verify(state, sha, new_run=False):
    admin = acceptance.client(state)
    acceptance.asset_runtime(admin, state, sha)
    owner = session_for(state, state['asset_permission_users']['admin'])
    reader = session_for(state, state['asset_permission_users']['viewer'])
    scenario = state['private_asset_scenario']
    if new_run:
        current = acceptance.call(owner, state, 'GET', '/api/v1/knowledge/' + scenario['document_id'])['data']
        assert current['parse_status'] == 'completed', 'start a new run only from a readable completed fixture'
        previous = {key: scenario.pop(key) for key in [
            'records', 'checks', 'trash_operation', 'restore_operation', 'completed',
            'before_trash', 'chunks',
        ] if key in scenario}
        scenario.setdefault('verification_runs', []).append(previous)
        acceptance.save(state)
    scenario.setdefault('checks', [])
    checks = scenario['checks']
    route = '/api/v1/knowledge/' + scenario['document_id']

    def check(name, passed, **facts):
        checks.append(dict(check=name, status='PASS' if passed else 'FAIL', **facts))
        acceptance.save(state)

    if not scenario.get('records'):
        original = acceptance.call(owner, state, 'GET', route)['data']
        assert original['parse_status'] == 'completed', 'private parse must complete before this restore scenario'
        scenario['before_trash'] = original
        chunks = acceptance.call(owner, state, 'GET', '/api/v1/chunks/' + scenario['document_id'])['data']
        assert chunks
        scenario['chunks'] = chunks
        acceptance.save(state)
        for label, client in [('system admin and space owner', admin), ('same-space reader', reader)]:
            for target in [route, route + '/download', '/api/v1/chunks/' + scenario['document_id'],
                           '/api/v1/chunks/by-id/' + chunks[0]['id']]:
                response = client.get(state['base_url'] + target, timeout=30)
                check(label + ' cannot obtain private content through ' + target,
                      response.status_code in [403, 404], http_status=response.status_code)
        response = admin.post(state['base_url'] + '/api/v1/knowledge-assets/trash', json={
            'ids': [state['asset_documents']['asset-p0-original.docx']['id'], scenario['document_id']],
            'operation_id': uuid.uuid4().hex,
        }, timeout=30)
        check('mixed-authority batch deletion rejects entire selection', response.status_code in [403, 404])
        response = admin.get(state['base_url'] + '/api/v1/knowledge/' +
                             state['asset_documents']['asset-p0-original.docx']['id'], timeout=30)
        check('denied batch leaves ordinary sibling active', response.status_code == 200)
        scenario.setdefault('trash_operation', uuid.uuid4().hex)
        acceptance.save(state)
        response = acceptance.call(owner, state, 'POST', '/api/v1/knowledge-assets/trash', json={
            'ids': [scenario['document_id']], 'operation_id': scenario['trash_operation'],
        })
        scenario['records'] = response['data']['records']
        acceptance.save(state)
    query = {'scope': 'enterprise', 'knowledge_base_id': scenario['kb_id']}
    page = acceptance.call(admin, state, 'GET', '/api/v1/knowledge-assets/recycle-bin', params=query)['data']
    check('enterprise governance projects only opaque private inventory', page['total'] == 1 and
          len(page['items']) == 1 and page['items'][0]['metadata_redacted'] and
          all(not page['items'][0].get(field) for field in ['title', 'actor_id', 'reason']))
    query['search'] = scenario['marker']
    page = acceptance.call(admin, state, 'GET', '/api/v1/knowledge-assets/recycle-bin', params=query)['data']
    check('sensitive filename search and count provide no oracle', page['total'] == 0 and not page['items'])
    response = admin.get(state['base_url'] + route + '/download', timeout=30)
    check('governance listing cannot download retained private bytes', response.status_code in [403, 404])
    scenario.setdefault('restore_operation', uuid.uuid4().hex)
    acceptance.save(state)
    response = acceptance.call(owner, state, 'POST', '/api/v1/knowledge-assets/restore', json={
        'record_ids': [row['record_id'] for row in scenario['records']],
        'operation_id': scenario['restore_operation'],
    })
    check('current private owner restores original asset', all(row['state'] == 'active'
          for row in response['data']['records']))
    current = acceptance.call(owner, state, 'GET', route)['data']
    check('private identity, original submitter and metadata retained', all(current.get(field) ==
          scenario['before_trash'].get(field) for field in ['id', 'knowledge_base_id', 'tenant_id',
          'created_at', 'metadata', 'custom_metadata', 'file_name']))
    response = owner.get(state['base_url'] + route + '/download', timeout=30)
    check('private original file Hash retained', response.status_code == 200 and
          hashlib.sha256(response.content).hexdigest() == scenario['sha256'])
    response = admin.get(state['base_url'] + route, timeout=30)
    check('restoration grants no private body access to system admin', response.status_code in [403, 404])
    receipt = {'source_sha': sha, 'scope': 'actual private owner vs system/space governance and batch authority',
               'status': 'PASS' if all(row['status'] == 'PASS' for row in checks) else 'FAIL',
               'checks': checks, 'knowledge_id': scenario['document_id'],
               'historical_resource_links': 'NOT_RUN', 'mcp_private_key': 'NOT_RUN'}
    destination = acceptance.ROOT / 'docs/development/knowledge-asset-protection/evidence/rest-private-isolation.json'
    destination.write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf8')
    scenario['completed'] = receipt['status'] == 'PASS'
    acceptance.save(state)
    print(json.dumps(receipt))
    return receipt['status']


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('action', choices=['seed', 'verify'])
    parser.add_argument('--source-sha', required=True)
    parser.add_argument('--new-run', action='store_true', help='archive prior encrypted run state and repeat on the same active fixture')
    args = parser.parse_args()
    stored = json.loads(acceptance.crypto.crypt(acceptance.PRIVATE.read_bytes(), False))
    if args.action == 'seed':
        assert not args.new_run
        seed(stored, args.source_sha)
    else:
        raise SystemExit(0 if verify(stored, args.source_sha, args.new_run) == 'PASS' else 1)
