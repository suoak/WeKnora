"""Real REST role/revocation acceptance using only newly created test users.

Passwords, JWTs and full user records remain in the existing task DPAPI state.
No historical memberships or knowledge are changed.
"""
import argparse
import hashlib
import json
import uuid

import knowledge_asset_acceptance as acceptance


def session_for(state, user):
    return acceptance.client(dict(state, login=user['login']))


def seed_users(state, admin):
    users = state.setdefault('asset_permission_users', {})
    for role in ['viewer', 'contributor', 'admin']:
        if role not in users:
            name = 'asset_p0_' + role + '_' + uuid.uuid4().hex[:10]
            users[role] = {'username': name, 'email': name + '@example.invalid',
                           'password': 'AssetP0!' + uuid.uuid4().hex[:20] + 'Qz'}
            acceptance.save(state)
        user = users[role]
        if not user.get('id'):
            if len(user['password']) > 32:
                user['password'] = 'AssetP0!' + uuid.uuid4().hex[:20] + 'Qz'
                acceptance.save(state)
            response = acceptance.call(admin, state, 'POST', '/api/v1/system/admin/users/create', json={
                'username': user['username'], 'email': user['email'], 'password': user['password'],
            })
            user['id'] = response['user']['id']
            acceptance.save(state)
        if not user.get('membership_created'):
            acceptance.call(admin, state, 'POST', '/api/v1/tenants/10031/members',
                            json={'email': user['email'], 'role': role})
            user['membership_created'] = True
            acceptance.save(state)
        if not user.get('login'):
            user['login'] = acceptance.call(admin, state, 'POST', '/api/v1/auth/login',
                                           json={'email': user['email'], 'password': user['password']})
            acceptance.save(state)
            client = session_for(state, user)
            user['login'] = acceptance.call(client, state, 'POST', '/api/v1/auth/switch-tenant',
                                           json={'tenant_id': 10031})
            acceptance.save(state)
    return users


def run(state, sha):
    admin = acceptance.client(state)
    acceptance.asset_runtime(admin, state, sha)
    users = seed_users(state, admin)
    scenario = state.setdefault('role_revocation_scenario', {
        'source_sha': sha, 'trash_operation': uuid.uuid4().hex, 'restore_operation': uuid.uuid4().hex,
        'checks': [],
    })
    assert scenario['source_sha'] == sha
    acceptance.save(state)
    checks = scenario['checks']
    word = state['asset_documents']['asset-p0-original.docx']
    route = '/api/v1/knowledge/' + word['id']

    def check(name, passed, **facts):
        checks.append(dict(check=name, status='PASS' if passed else 'FAIL', **facts))
        acceptance.save(state)

    reader = session_for(state, users['viewer'])
    editor = session_for(state, users['contributor'])
    space_admin = session_for(state, users['admin'])
    if not scenario.get('records'):
        for role in ['viewer', 'contributor', 'admin']:
            response = session_for(state, users[role]).get(state['base_url'] + route, timeout=30)
            check(role + ' ordinary team document read', response.status_code == 200, http_status=response.status_code)
        response = reader.post(state['base_url'] + '/api/v1/knowledge-assets/trash',
                               json={'ids': [word['id']], 'operation_id': uuid.uuid4().hex}, timeout=30)
        check('reader cannot trash', response.status_code == 403, http_status=response.status_code)
        response = acceptance.call(editor, state, 'POST', '/api/v1/knowledge-assets/trash',
            json={'ids': [word['id']], 'operation_id': scenario['trash_operation']})
        scenario['records'] = response['data']['records']
        acceptance.save(state)
        check('Editor may trash another uploader team document without approval',
              len(scenario['records']) == 1 and scenario['records'][0]['state'] == 'trashed')
        own = acceptance.call(editor, state, 'GET', '/api/v1/knowledge-assets/recycle-bin',
                              params={'scope': 'mine', 'knowledge_base_id': state['asset_kb_id']})['data']
        check('Editor sees own recycle record', own['total'] == 1 and
              own['items'][0]['knowledge_id'] == word['id'] and own['items'][0]['can_restore'])
        for scope in ['space', 'enterprise']:
            response = reader.get(state['base_url'] + '/api/v1/knowledge-assets/recycle-bin',
                                  params={'scope': scope}, timeout=30)
            check('reader denied ' + scope + ' governance', response.status_code == 403,
                  http_status=response.status_code)
        own = acceptance.call(reader, state, 'GET', '/api/v1/knowledge-assets/recycle-bin',
                              params={'scope': 'mine', 'knowledge_base_id': state['asset_kb_id']})['data']
        check('reader own recycle list leaks no other actor record', own['total'] == 0 and not own['items'])
        space = acceptance.call(space_admin, state, 'GET', '/api/v1/knowledge-assets/recycle-bin',
                                params={'scope': 'space', 'knowledge_base_id': state['asset_kb_id']})['data']
        check('current space admin sees restorable space record', space['total'] == 1 and
              space['items'][0]['knowledge_id'] == word['id'] and space['items'][0]['can_restore'])
        scenario['deleted_checks_complete'] = True
        acceptance.save(state)
    assert scenario.get('deleted_checks_complete'), 'inspect an interrupted deletion before proceeding'
    if not scenario.get('editor_revoked'):
        acceptance.call(admin, state, 'DELETE', '/api/v1/tenants/10031/members/' + users['contributor']['id'])
        scenario['editor_revoked'] = True
        acceptance.save(state)
    # Keep the pre-revocation JWT: a fresh login would fail to exercise stale authority.
    request = {'record_ids': [row['record_id'] for row in scenario['records']],
               'operation_id': scenario['restore_operation']}
    response = editor.post(state['base_url'] + '/api/v1/knowledge-assets/restore', json=request, timeout=30)
    check('revoked Editor cannot restore using live old JWT', response.status_code in [401, 403],
          http_status=response.status_code)
    response = editor.get(state['base_url'] + '/api/v1/knowledge-assets/recycle-bin',
                          params={'scope': 'mine', 'search': 'asset-p0-original'}, timeout=30)
    no_metadata = response.status_code in [401, 403]
    if response.status_code == 200:
        result = response.json()['data']
        no_metadata = result['total'] == 0 and not result['items']
    check('revoked actor recycle search and count reveal no former asset', no_metadata)
    response = acceptance.call(space_admin, state, 'POST', '/api/v1/knowledge-assets/restore', json=request)
    check('current space admin restores original asset after actor revocation',
          all(row['state'] == 'active' for row in response['data']['records']))
    response = editor.get(state['base_url'] + route, timeout=30)
    check('restore does not reinstate revoked membership', response.status_code in [401, 403, 404],
          http_status=response.status_code)
    response = reader.get(state['base_url'] + route, timeout=30)
    check('remaining reader keeps ordinary restored access', response.status_code == 200)
    response = admin.get(state['base_url'] + route + '/download', timeout=30)
    check('original bytes preserved across role revocation restore', response.status_code == 200 and
          hashlib.sha256(response.content).hexdigest() == word['sha256'])
    receipt = {'source_sha': sha, 'scope': 'real REST new reader/Editor/space-admin and live old JWT revocation',
               'status': 'PASS' if all(row['status'] == 'PASS' for row in checks) else 'FAIL',
               'checks': checks, 'private_document_isolation': 'NOT_RUN', 'cross_space': 'NOT_RUN',
               'personal_key': 'NOT_RUN', 'fixture_users': {role: user['id'] for role, user in users.items()}}
    destination = acceptance.ROOT / 'docs/development/knowledge-asset-protection/evidence/rest-role-revocation.json'
    destination.write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf8')
    print(json.dumps(receipt))


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--source-sha', required=True)
    args = parser.parse_args()
    stored = json.loads(acceptance.crypto.crypt(acceptance.PRIVATE.read_bytes(), False))
    run(stored, args.source_sha)
