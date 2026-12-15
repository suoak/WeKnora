"""Run one real scoped RAG conversation and reauthorized history read.

This is pipeline/model liveness evidence, not a knowledge recall benchmark.
"""
import argparse
import json
from pathlib import Path

from cross_workspace_live_common import LiveHTTPClient
from office_test_remote import connect
from web_workspace_http_fixtures import FixtureActor, open_verified_fixture_api


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--manifest', required=True, type=Path)
    parser.add_argument('--chat-model', required=True)
    parser.add_argument('--output', required=True, type=Path)
    args = parser.parse_args()
    manifest = json.loads(args.manifest.read_text(encoding='utf-8'))
    result = {'status': 'FAIL', 'source_sha': manifest['source_sha'], 'knowledge_recall_verified': False}
    args.output.mkdir(parents=True, exist_ok=True)
    with open_verified_fixture_api(manifest) as api:
        with connect() as client:
            with client.open_sftp() as sftp, sftp.file(manifest['remote_dir'] + '/root-fixture-private.json') as handle:
                state = json.loads(handle.read())
        original = FixtureActor(**state['actors']['subject'])
        actor = api.login(original.email, original.password)
        created = api.request('POST', '/api/v1/sessions', {'title': 'Scoped pipeline liveness'}, actor)
        session = created['data']['id']
        result['session_id'] = session
        client = LiveHTTPClient(api.origin, [actor.token, actor.password, actor.refresh_token])
        streamed = client.stream_sse('POST', '/api/v1/knowledge-chat/' + session, token=actor.token,
                                    headers={'X-Tenant-ID': str(actor.tenant_id)}, timeout=90, body={
                                        'query': 'Please reply with a brief greeting.',
                                        'agent_id': 'builtin-quick-answer', 'summary_model_id': args.chat_model,
                                        'disable_title': True,
                                        'knowledge_scope': {'mode': 'selected', 'tenant_ids': [state['spaces']['A']]},
                                    })
        result['stream'] = streamed
        try:
            assert streamed['status'] == 200 and streamed['answer_text'] and not streamed['error_events']
            history = api.request('GET', '/api/v1/messages/' + session + '/load', actor=actor)
            assistants = [row for row in history.get('data', []) if row.get('role') == 'assistant']
            assert len(assistants) == 1
            assert assistants[0].get('is_completed') and assistants[0].get('knowledge_scope_bound')
            assert streamed['answer_text'] in assistants[0].get('content', '')
            replay = client.stream_sse(
                'GET', '/api/v1/sessions/continue-stream/' + session +
                '?message_id=' + assistants[0]['id'] + '&resource_urls=public',
                token=actor.token, headers={'X-Tenant-ID': str(actor.tenant_id)}, timeout=30,
            )
            result['completed_stream_replay'] = replay
            assert replay['status'] == 200 and not replay['error_events']
            assert replay['answer_text'] == streamed['answer_text']
            result.update(status='PASS', history_reauthorization_passed=True,
                          assistant_message_id=assistants[0]['id'], model_pipeline_liveness=True,
                          completed_stream_replay_passed=True)
        except AssertionError:
            result['failure'] = 'Scoped stream/history did not satisfy the live contract'
        (args.output / 'result.json').write_text(json.dumps(result, indent=2) + '\n', encoding='utf-8')
    print(json.dumps({key: result.get(key) for key in ('status', 'session_id', 'failure', 'model_pipeline_liveness')}))
    raise SystemExit(0 if result['status'] == 'PASS' else 1)


if __name__ == '__main__':
    main()
