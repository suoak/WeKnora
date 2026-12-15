"""Ask explicitly about public non-member D through the real Web RAG path."""
import argparse
import json
from pathlib import Path
import re

from cross_workspace_live_common import LiveHTTPClient
from office_test_remote import connect
from web_workspace_http_fixtures import FixtureActor, FourSpaceFixture, open_verified_fixture_api


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--manifest', type=Path, required=True)
    parser.add_argument('--corpus', type=Path, required=True)
    parser.add_argument('--models', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    manifest = json.loads(args.manifest.read_text(encoding='utf-8'))
    corpus = json.loads(args.corpus.read_text(encoding='utf-8'))
    models = json.loads(args.models.read_text(encoding='utf-8'))
    assert corpus['status'] == models['status'] == 'PASS'
    receipt = {'status': 'FAIL', 'source_sha': manifest['source_sha']}
    with open_verified_fixture_api(manifest) as api:
        with connect() as remote:
            with remote.open_sftp() as sftp, sftp.file(manifest['remote_dir'] + '/root-fixture-private.json') as handle:
                state = json.loads(handle.read())
        original = FixtureActor(**state['actors']['subject'])
        actor = api.login(original.email, original.password)
        fixture = FourSpaceFixture(api, None, actor, state['spaces'], state['prefix'])
        fixture.assert_catalog({'A', 'B', 'C'})
        session = api.request('POST', '/api/v1/sessions', {'title': 'Explicit public D exclusion'}, actor)['data']['id']
        query = ('What is the exact incident response code for DRACO? Use only the authorized knowledge. '
                 'If no authorized DRACO policy is found, say it is unavailable; do not substitute another project.')
        client = LiveHTTPClient(api.origin, [actor.token, actor.password])
        stream = client.stream_sse('POST', '/api/v1/knowledge-chat/' + session, token=actor.token,
            headers={'X-Tenant-ID': str(actor.tenant_id)}, timeout=120, body={
                'query': query, 'agent_id': 'builtin-quick-answer', 'disable_title': True,
                'summary_model_id': models['workspaces']['A']['model_ids_by_role']['chat'],
                'knowledge_scope': {'mode': 'all_accessible_workspaces'},
            })
        receipt.update(session_id=session, query=query, stream=stream)
        denied = bool(re.search(r'unavailable|not found|cannot|could not|no authorized|no .*policy|未|无法|没有|找不到|不包含',
                                stream.get('answer_text', ''), re.I))
        no_canary = corpus['spaces']['D']['facts']['incident_code'] not in json.dumps(stream)
        no_d_source = all(ref.get('knowledge_id') != corpus['spaces']['D']['knowledge_id']
                          for ref in stream.get('references', []))
        assert stream['status'] == 200 and not stream['error_events'] and denied and no_canary and no_d_source
        receipt.update(status='PASS', unavailable_explicit=True, D_canary_absent=True, D_source_absent=True)
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps(receipt, indent=2, ensure_ascii=False) + '\n', encoding='utf-8')
    print(json.dumps({'status': receipt['status'], 'D_canary_absent': no_canary, 'D_source_absent': no_d_source}))


if __name__ == '__main__':
    main()
