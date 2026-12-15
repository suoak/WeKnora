"""Delete only a new fictional fixture document and recheck its prior evidence.

Uses real APIs and one model request. Existing corpus documents, memberships,
accounts, model settings and services are never modified.
"""
import argparse
import hashlib
import json
from pathlib import Path
import time
import uuid

from cross_workspace_live_common import LiveHTTPClient
from office_test_remote import connect
from web_workspace_http_fixtures import FixtureActor, open_verified_fixture_api


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--manifest', type=Path, required=True)
    parser.add_argument('--models', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    manifest = json.loads(args.manifest.read_text(encoding='utf-8'))
    models = json.loads(args.models.read_text(encoding='utf-8'))
    assert models['status'] == 'PASS' and models['source_sha'] == manifest['source_sha']
    receipt = {'status': 'IN_PROGRESS', 'source_sha': manifest['source_sha'],
               'kind': 'real document deletion and prior evidence reauthorization', 'checks': []}
    args.output.parent.mkdir(parents=True, exist_ok=True)

    def save():
        args.output.write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf-8')

    with open_verified_fixture_api(manifest) as api:
        with connect() as remote:
            with remote.open_sftp() as sftp, sftp.file(manifest['remote_dir'] + '/root-fixture-private.json') as handle:
                state = json.loads(handle.read())
        original = FixtureActor(**state['actors']['subject'])
        actor = api.login(original.email, original.password)
        assert state['fixture_ready'] and state['source_sha'] == manifest['source_sha']
        assert actor.tenant_id == state['spaces']['A']
        binding = models['workspaces']['A']['model_ids_by_role']
        label = 'document-lifecycle-' + uuid.uuid4().hex[:12]
        code = 'LYRA-FIXTURE-' + hashlib.sha256(label.encode()).hexdigest()[:16].upper()
        text = '# LYRA lifecycle policy\n\nFictional test knowledge only.\nThe LYRA response code is ' + code + '.\n'
        document = None
        deleted = False
        try:
            kb = api.request('POST', '/api/v1/knowledge-bases', {
                'name': label, 'type': 'document', 'embedding_model_id': binding['embedding_compatible'],
                'summary_model_id': binding['chat'],
                'indexing_strategy': {'vector_enabled': True, 'keyword_enabled': True,
                                      'wiki_enabled': False, 'graph_enabled': False},
                'chunking_config': {'chunk_size': 1024, 'chunk_overlap': 64},
            }, actor)['data']
            assert kb['tenant_id'] == actor.tenant_id
            receipt['knowledge_base_id'] = kb['id']
            save()
            document = api.request('POST', '/api/v1/knowledge-bases/' + kb['id'] + '/knowledge/manual', {
                'title': label + ' LYRA', 'content': text, 'status': 'publish', 'channel': 'web',
            }, actor)['data']['id']
            receipt['knowledge_id'] = document
            save()
            deadline = time.monotonic() + 120
            while True:
                row = api.request('GET', '/api/v1/knowledge/' + document, actor=actor)['data']
                if row.get('parse_status') == 'completed' and row.get('enable_status') == 'enabled':
                    break
                assert row.get('parse_status') not in ('failed', 'error', 'cancelled')
                assert time.monotonic() < deadline, 'Fixture indexing timed out'
                time.sleep(1)
            session = api.request('POST', '/api/v1/sessions', {'title': label}, actor)['data']['id']
            receipt['session_id'] = session
            scope = {'mode': 'selected', 'tenant_ids': [actor.tenant_id], 'knowledge_base_ids': [kb['id']]}
            client = LiveHTTPClient(api.origin, [actor.password, actor.token, actor.refresh_token])
            answer = client.stream_sse('POST', '/api/v1/knowledge-chat/' + session, token=actor.token,
                headers={'X-Tenant-ID': str(actor.tenant_id)}, timeout=120, body={
                    'query': 'What is the LYRA response code? Quote it exactly from the cited policy.',
                    'agent_id': 'builtin-quick-answer', 'summary_model_id': binding['chat'],
                    'knowledge_scope': scope, 'knowledge_ids': [document],
                    'reasoning_effort': 'off', 'disable_title': True,
                })
            receipt['answer'] = answer
            save()
            assert answer['status'] == 200 and code in answer['answer_text'] and not answer['error_events']
            assert any(ref.get('knowledge_id') == document for ref in answer['references'])
            history = api.request('GET', '/api/v1/messages/' + session + '/load', actor=actor)['data']
            assistant = next(row for row in history if row['role'] == 'assistant')
            assert assistant['is_completed'] and code in assistant['content']
            message = assistant['id']
            route = '/api/v1/sessions/' + session + '/messages/' + message + '/knowledge/' + document
            assert api.request('GET', route, actor=actor)['data']['id'] == document
            receipt['checks'].append('new_document_real_answer_and_message_source_authorized_before_deletion')
            save()
            response = api.request('DELETE', '/api/v1/knowledge/' + document, actor=actor)
            receipt['delete_task_id'] = (response.get('data') or {}).get('task_id')
            receipt['delete_submitted_for_this_new_document_only'] = True
            save()
            deadline = time.monotonic() + 90
            while True:
                api.request('GET', '/api/v1/knowledge/' + document, actor=actor, expected=(200, 404))
                if api.requests[-1]['status'] == 404:
                    deleted = True
                    break
                assert time.monotonic() < deadline, 'Asynchronous fixture deletion timed out'
                time.sleep(1)
            receipt['checks'].append('real_async_delete_removes_only_the_new_fixture_document')
            api.request('GET', route, actor=actor, expected=(403, 404))
            api.request('GET', route + '/preview', actor=actor, expected=(403, 404))
            receipt['checks'].append('deleted_source_metadata_and_preview_denied')
            history = api.request('GET', '/api/v1/messages/' + session + '/load?resource_urls=public', actor=actor)
            assert code not in json.dumps(history)
            withheld = next(row for row in history['data'] if row['id'] == message)
            assert not withheld.get('content') and not withheld.get('knowledge_references') and not withheld.get('agent_steps')
            receipt['checks'].append('deleted_source_withholds_previously_completed_answer_and_evidence')
            replay = client.stream_sse('GET', '/api/v1/sessions/continue-stream/' + session + '?message_id=' + message,
                token=actor.token, headers={'X-Tenant-ID': str(actor.tenant_id)}, timeout=15)
            assert replay['status'] in (403, 404) and not replay['answer_text']
            receipt['checks'].append('deleted_source_cannot_replay_completed_SSE_buffer')
            receipt['status'] = 'PASS'
        except Exception as error:
            receipt.update(status='FAIL', failure=str(error) or type(error).__name__)
            raise
        finally:
            # Cleanup is restricted to the exact document created above. Never
            # delete an original corpus document or change a user's grants.
            if document and not deleted and not receipt.get('delete_submitted_for_this_new_document_only'):
                try:
                    api.request('DELETE', '/api/v1/knowledge/' + document, actor=actor)
                    receipt['cleanup_delete_submitted'] = True
                except Exception as cleanup_error:
                    receipt['cleanup_error'] = str(cleanup_error) or type(cleanup_error).__name__
            receipt['document_deleted_confirmed'] = deleted
            receipt['requests'] = api.requests
            save()
    print(json.dumps({'status': receipt['status'], 'checks': receipt['checks'], 'knowledge_id': document}))


if __name__ == '__main__':
    main()
