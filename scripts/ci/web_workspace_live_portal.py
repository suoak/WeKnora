"""Publish controlled D and verify the real Personal MCP/Web scope separation."""
import argparse
import json
from pathlib import Path

from cross_workspace_live_common import LiveHTTPClient
from office_test_remote import connect
from web_workspace_http_fixtures import FixtureActor, FourSpaceFixture, open_verified_fixture_api


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--manifest', type=Path, required=True)
    parser.add_argument('--corpus', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    manifest = json.loads(args.manifest.read_text(encoding='utf-8'))
    corpus = json.loads(args.corpus.read_text(encoding='utf-8'))
    assert corpus['status'] == 'PASS' and corpus['source_sha'] == manifest['source_sha']
    receipt = {'status': 'FAIL', 'source_sha': manifest['source_sha']}
    args.output.parent.mkdir(parents=True, exist_ok=True)
    with open_verified_fixture_api(manifest) as api:
        with connect() as remote:
            with remote.open_sftp() as sftp, sftp.file(manifest['remote_dir'] + '/root-fixture-private.json') as handle:
                state = json.loads(handle.read())
        original_subject = FixtureActor(**state['actors']['subject'])
        original_admin = FixtureActor(**state['actors']['admin'])
        subject = api.login(original_subject.email, original_subject.password)
        admin = api.login(original_admin.email, original_admin.password)
        fixture = FourSpaceFixture(api, admin, subject, state['spaces'], state['prefix'])
        fixture.assert_catalog({'A', 'B', 'C'})
        tenant = state['spaces']['D']
        base = '/api/v1/system/admin/portal/spaces/' + str(tenant)
        api.request('PUT', base, {'display_name': state['prefix'] + '-D public controlled policies',
            'description': 'Fictional acceptance knowledge, public on Portal only.', 'category': 'acceptance',
            'stages': ['testing'], 'allow_access_request': True}, admin)
        receipt['publication'] = api.request('POST', base + '/publish', actor=admin)
        receipt['public_knowledge_scope'] = api.request('GET', base + '/public-knowledge', actor=admin)
        assert receipt['public_knowledge_scope']['data']['portal_published']
        public_rows = receipt['public_knowledge_scope']['data']['knowledge_bases']
        assert any(row['knowledge_base_id'] == corpus['spaces']['D']['knowledge_base_id'] and
                   row['ready_documents'] >= 1 and not row['public_blocked'] for row in public_rows)
        receipt['subject_portal'] = api.request('GET', '/api/v1/portal/spaces', actor=subject)
        assert str(tenant) in json.dumps(receipt['subject_portal'])
        receipt['web_catalog'] = fixture.assert_catalog({'A', 'B', 'C'})
        created = api.request('POST', '/api/v1/mcp-api-keys', {
            'name': 'Controlled Portal separation regression', 'personal_scope_mode': 'dynamic_all',
            'client_type': 'generic', 'capabilities': ['retrieve', 'enterprise_retrieve'],
            'tenant_scopes': [{'tenant_id': state['spaces']['A'], 'kb_scope_mode': 'all'}],
        }, subject)['data']
        key = created['token']
        key_id = created['id']
        receipt['personal_key_id'] = key_id
        try:
            client = LiveHTTPClient(api.origin, [subject.token, subject.password, key])
            receipt['mcp_catalog'] = client.mcp_call('/api/v1/mcp/personal', api_key=key,
                tool_name='list_knowledge_bases', arguments={})
            raw = json.dumps(receipt['mcp_catalog'])
            assert corpus['spaces']['D']['knowledge_base_id'] in raw
            receipt['mcp_D_keyword_search'] = client.mcp_call('/api/v1/mcp/personal', api_key=key,
                tool_name='search_knowledge', arguments={'query': 'DRACO', 'mode': 'keyword',
                    'knowledge_base_ids': [corpus['spaces']['D']['knowledge_base_id']]})
            assert corpus['spaces']['D']['facts']['incident_code'] in json.dumps(receipt['mcp_D_keyword_search'])
            receipt['mcp_D_document_read'] = client.mcp_call('/api/v1/mcp/personal', api_key=key,
                tool_name='read_document', arguments={'knowledge_id': corpus['spaces']['D']['knowledge_id']})
            assert corpus['spaces']['D']['facts']['incident_code'] in json.dumps(receipt['mcp_D_document_read'])
            receipt['status'] = 'PASS'
        finally:
            api.request('DELETE', '/api/v1/mcp-api-keys/' + str(key_id), actor=subject)
            receipt['key_revoked_after_test'] = True
            receipt['requests'] = api.requests
            args.output.write_text(json.dumps(receipt, indent=2, ensure_ascii=False) + '\n', encoding='utf-8')
        fixed = api.request('POST', '/api/v1/mcp-api-keys', {
            'name': 'Controlled fixed A scope regression', 'personal_scope_mode': 'fixed',
            'client_type': 'generic', 'capabilities': ['retrieve'],
            'tenant_scopes': [{'tenant_id': state['spaces']['A'], 'kb_scope_mode': 'all'}],
        }, subject)['data']
        receipt['status'] = 'FAIL'
        try:
            fixed_client = LiveHTTPClient(api.origin, [subject.token, subject.password, fixed['token']])
            catalog = fixed_client.mcp_call('/api/v1/mcp/personal', api_key=fixed['token'],
                                            tool_name='list_knowledge_bases', arguments={})
            receipt['fixed_A_catalog'] = catalog
            raw = json.dumps(catalog)
            assert corpus['spaces']['A']['knowledge_base_id'] in raw
            assert all(corpus['spaces'][space]['knowledge_base_id'] not in raw for space in 'BCD')
            denied = fixed_client.mcp_call('/api/v1/mcp/personal', api_key=fixed['token'],
                tool_name='read_document', arguments={'knowledge_id': corpus['spaces']['D']['knowledge_id']})
            receipt['fixed_A_D_read_denied'] = denied
            assert corpus['spaces']['D']['facts']['incident_code'] not in json.dumps(denied)
            assert denied.get('error') or (denied.get('result') or {}).get('isError') or denied.get('status') in (401, 403)
            machine_catalog = fixed_client.request_json('GET', '/api/v1/sessions/knowledge-scope/catalog',
                headers={'X-API-Key': fixed['token'], 'X-Tenant-ID': str(state['spaces']['A'])})
            receipt['personal_key_web_catalog_denied'] = machine_catalog
            assert machine_catalog['status'] == 403
            forged_header = fixed_client.request_json('GET', '/api/v1/sessions/knowledge-scope/catalog',
                token=subject.token, headers={'X-Tenant-ID': str(state['spaces']['D'])})
            receipt['web_forged_D_tenant_header_denied'] = forged_header
            assert forged_header['status'] == 403
            receipt['status'] = 'PASS'
        finally:
            api.request('DELETE', '/api/v1/mcp-api-keys/' + str(fixed['id']), actor=subject)
            receipt['fixed_key_revoked_after_test'] = True
            receipt['requests'] = api.requests
            args.output.write_text(json.dumps(receipt, indent=2, ensure_ascii=False) + '\n', encoding='utf-8')
    print(json.dumps({'status': receipt['status'], 'portal_public_d': True,
                      'web_catalog_spaces': ['A', 'B', 'C'], 'personal_mcp_d': receipt['status'] == 'PASS'}))


if __name__ == '__main__':
    main()
