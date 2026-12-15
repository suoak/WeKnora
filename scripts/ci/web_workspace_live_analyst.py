"""Run one real cross-workspace Data Analyst request on an existing XLSX fixture.

No ingestion, model configuration, membership or lifecycle mutations. Source
bytes are checked through the persisted message's live authorization routes.
"""
import argparse
import json
from pathlib import Path
import re

from cross_workspace_live_common import LiveHTTPClient
from office_test_remote import connect
from web_workspace_http_fixtures import FixtureActor, open_verified_fixture_api


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--manifest', type=Path, required=True)
    parser.add_argument('--models', type=Path, required=True)
    parser.add_argument('--derived', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    manifest = json.loads(args.manifest.read_text(encoding='utf-8'))
    models = json.loads(args.models.read_text(encoding='utf-8'))
    derived = json.loads(args.derived.read_text(encoding='utf-8'))
    assert models['status'] == 'PASS' and models['source_sha'] == derived['source_sha'] == manifest['source_sha']
    xlsx = derived['derived']['xlsx']
    document = xlsx['knowledge_id']
    kb = xlsx['knowledge_base_id']
    assert xlsx['indexed'] is True
    receipt = {'status': 'IN_PROGRESS', 'source_sha': manifest['source_sha'], 'checks': [],
               'knowledge_id': document, 'knowledge_base_id': kb, 'qa_requests': 0,
               'citation_browser_verified': False}
    args.output.parent.mkdir(parents=True, exist_ok=True)

    def save():
        args.output.write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf-8')

    with open_verified_fixture_api(manifest) as api:
        with connect() as remote:
            with remote.open_sftp() as sftp, sftp.file(manifest['remote_dir'] + '/root-fixture-private.json') as handle:
                state = json.loads(handle.read())
        original = FixtureActor(**state['actors']['subject'])
        actor = api.login(original.email, original.password)
        assert actor.tenant_id == state['spaces']['A'] and actor.tenant_id != state['spaces']['B']
        client = LiveHTTPClient(api.origin, [actor.token, actor.password, actor.refresh_token])
        try:
            session = api.request('POST', '/api/v1/sessions', {'title': 'Controlled cross-workspace XLSX sum'}, actor)['data']['id']
            receipt['session_id'] = session
            receipt['qa_requests'] = 1
            save()
            body = {
                'query': 'Use data_schema and data_analysis to inspect the supplied Excel document ' + document +
                         ' and calculate SUM(Amount) across its data rows. Report the exact numeric total and cite the file. '
                         'Do not guess the values or use any other document.',
                'agent_id': 'builtin-data-analyst', 'summary_model_id': models['workspaces']['A']['model_ids_by_role']['chat'],
                'knowledge_scope': {'mode': 'selected', 'tenant_ids': [state['spaces']['B']], 'knowledge_base_ids': [kb]},
                'knowledge_ids': [document], 'reasoning_effort': 'off', 'disable_title': True,
            }
            stream = client.stream_sse('POST', '/api/v1/agent-chat/' + session, body=body, token=actor.token,
                headers={'X-Tenant-ID': str(actor.tenant_id)}, timeout=180)
            receipt['stream'] = stream
            save()
            history = api.request('GET', '/api/v1/messages/' + session + '/load', actor=actor)['data']
            rows = [row for row in history if row.get('role') == 'assistant']
            receipt['assistant_history'] = rows
            save()
            assert len(rows) == 1 and rows[0]['is_completed'] and stream['status'] == 200 and not stream['error_events']
            answer = rows[0].get('content') or stream['answer_text']
            assert re.search(r'\b48\b', answer), 'The controlled two-row total was not returned'
            calls = [call for step in rows[0].get('agent_steps') or [] for call in step.get('tool_calls') or []]
            receipt['tool_names'] = [call.get('name') for call in calls]
            assert 'data_schema' in receipt['tool_names'] and 'data_analysis' in receipt['tool_names']
            successful = [call for call in calls if call.get('name') == 'data_analysis' and
                          isinstance(call.get('result'), dict) and call['result'].get('success') is True]
            assert any(re.search(r'\b48\b', json.dumps(call['result'])) for call in successful), 'No successful tool result proved the total'
            receipt['checks'].append('real_data_schema_and_data_analysis_return_sum_48_for_B_XLSX_from_A_session')
            route = '/api/v1/sessions/' + session + '/messages/' + rows[0]['id'] + '/knowledge/' + document
            metadata = api.request('GET', route, actor=actor)['data']
            assert metadata['tenant_id'] == state['spaces']['B'] and metadata['can_download_original'] is False
            receipt['source_metadata'] = metadata
            receipt['checks'].append('persisted_message_proves_B_source_owner_and_viewer_download_boundary')
            preview = client.request_raw('GET', route + '/preview', token=actor.token,
                                         headers={'X-Tenant-ID': str(actor.tenant_id)})
            receipt['preview'] = preview
            assert preview['status'] == 200 and preview['sha256'] == xlsx['generated_sha256']
            receipt['checks'].append('message_bound_XLSX_preview_bytes_equal_uploaded_fixture')
            api.request('GET', route + '/download', actor=actor, expected=(403,))
            receipt['checks'].append('B_viewer_original_download_remains_denied')
            receipt['status'] = 'PASS'
        except Exception as error:
            receipt.update(status='FAIL', failure=str(error) or type(error).__name__)
            raise
        finally:
            receipt['requests'] = api.requests
            save()
    print(json.dumps({'status': receipt['status'], 'checks': receipt['checks'], 'session_id': receipt['session_id']}))


if __name__ == '__main__':
    main()
