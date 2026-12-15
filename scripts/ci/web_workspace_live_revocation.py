"""Verify real message-bound sources and live membership revocation.

Only the isolated fixture membership is changed, always restored in finally.
No model call or document content mutation is performed.
"""
import argparse
import dataclasses
import json
from pathlib import Path

from cross_workspace_live_common import LiveHTTPClient
from office_test_remote import connect
from web_workspace_http_fixtures import FixtureActor, FourSpaceFixture, open_verified_fixture_api


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--manifest', type=Path, required=True)
    parser.add_argument('--corpus', type=Path, required=True)
    parser.add_argument('--answer', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    parser.add_argument('--models', type=Path, help='Also prove a fresh authorized continuation after revocation')
    args = parser.parse_args()
    manifest = json.loads(args.manifest.read_text(encoding='utf-8'))
    corpus = json.loads(args.corpus.read_text(encoding='utf-8'))
    answer = json.loads(args.answer.read_text(encoding='utf-8'))
    assert corpus['status'] == answer['status'] == 'PASS'
    assert corpus['source_sha'] == answer['source_sha'] == manifest['source_sha']
    session = answer['session_id']
    message = answer['assistant_history'][0]['id']
    bdoc = corpus['spaces']['B']['knowledge_id']
    ddoc = corpus['spaces']['D']['knowledge_id']
    bchunk = next(row['id'] for row in answer['stream']['references'] if row['knowledge_id'] == bdoc)
    route = '/api/v1/sessions/' + session + '/messages/' + message + '/knowledge/'
    evidence = {'status': 'FAIL', 'source_sha': manifest['source_sha'], 'session_id': session,
                'message_id': message, 'checks': [], 'generative_answer_requested': False}
    args.output.parent.mkdir(parents=True, exist_ok=True)
    with open_verified_fixture_api(manifest) as api:
        private = manifest['remote_dir'] + '/root-fixture-private.json'
        with connect() as remote:
            with remote.open_sftp() as sftp, sftp.file(private) as handle:
                state = json.loads(handle.read())
        subject = FixtureActor(**state['actors']['subject'])
        admin = FixtureActor(**state['actors']['admin'])
        def login(actor):
            live = api.login(actor.email, actor.password)
            actor.token, actor.refresh_token, actor.tenant_id = live.token, live.refresh_token, live.tenant_id
        login(subject)
        login(admin)
        fixture = FourSpaceFixture(api, admin, subject, state['spaces'], state['prefix'])
        revoked = False
        try:
            fixture.assert_catalog({'A', 'B', 'C'})
            meta = api.request('GET', route + bdoc, actor=subject)['data']
            assert meta['id'] == bdoc and meta['tenant_id'] == state['spaces']['B']
            assert meta['can_download_original'] is False
            evidence['checks'].append('cross_B_metadata_read_with_A_session_and_no_original_download_grant')
            chunk = api.request('GET', route + bdoc + '/chunks/' + bchunk, actor=subject)['data']
            assert corpus['spaces']['B']['facts']['project'] in chunk['content']
            evidence['checks'].append('cross_B_message_bound_chunk_read')
            api.request('GET', route + bdoc + '/download', actor=subject, expected=(403,))
            api.request('GET', route + ddoc, actor=subject, expected=(403, 404))
            evidence['checks'].append('viewer_original_download_and_uncited_D_metadata_denied')
            for field, value in [('knowledge_base_ids', corpus['spaces']['D']['knowledge_base_id']),
                                 ('knowledge_ids', ddoc)]:
                body = {'query': 'Controlled forged identifier admission test', field: [value],
                        'knowledge_scope': {'mode': 'all_accessible_workspaces'}, 'disable_title': True}
                if field == 'knowledge_base_ids':
                    response = api.request('POST', '/api/v1/knowledge-chat/' + session, body,
                                           subject, expected=(403,))
                    label = 'forged_D_KB_rejected_at_HTTP_admission_403'
                else:
                    # Document validation runs in the asynchronous retrieval admission;
                    # HTTP 200 alone does not mean the request was authorized.
                    client = LiveHTTPClient(api.origin, [subject.token, subject.password])
                    response = client.stream_sse('POST', '/api/v1/knowledge-chat/' + session,
                        body=body, token=subject.token,
                        headers={'X-Tenant-ID': str(subject.tenant_id)}, timeout=30)
                    assert response['status'] in (403, 200)
                    if response['status'] == 200:
                        assert response['error_events'] and not response['answer_text'] and not response['references']
                    evidence['forged_document_response'] = response
                    label = 'forged_D_document_rejected_without_answer_or_sources'
                assert corpus['spaces']['D']['facts']['incident_code'] not in json.dumps(response)
                evidence['checks'].append(label)
            api.revoke(admin, subject, state['spaces']['B'])
            revoked = True
            api.request('GET', route + bdoc, actor=subject, expected=(401,))
            evidence['checks'].append('old_JWT_rejected_after_B_revocation')
            login(subject)
            fixture.assert_catalog({'A', 'C'})
            history = api.request('GET', '/api/v1/messages/' + session + '/load?resource_urls=public', actor=subject)
            assert corpus['spaces']['B']['facts']['incident_code'] not in json.dumps(history)
            protected = [row for row in history['data'] if row['id'] == message]
            assert len(protected) == 1 and not protected[0].get('content')
            assert not protected[0].get('agent_steps') and not protected[0].get('knowledge_references')
            evidence['checks'].append('fresh_JWT_history_withholds_full_unreadable_answer_and_sources')
            api.request('GET', route + bdoc, actor=subject, expected=(403, 404))
            api.request('GET', route + bdoc + '/chunks/' + bchunk, actor=subject, expected=(403, 404))
            evidence['checks'].append('fresh_JWT_message_metadata_and_chunk_denied')
            client = LiveHTTPClient(api.origin, [subject.token, subject.password])
            replay = client.stream_sse('GET', '/api/v1/sessions/continue-stream/' + session +
                '?message_id=' + message, token=subject.token,
                headers={'X-Tenant-ID': str(subject.tenant_id)}, timeout=15)
            assert replay['status'] in (403, 404, 409) and not replay.get('answer_text')
            assert corpus['spaces']['B']['facts']['incident_code'] not in json.dumps(replay)
            evidence['revoked_stream_replay'] = replay
            evidence['checks'].append('completed_SSE_reconnect_denied_before_buffer_replay')
            if args.models:
                models = json.loads(args.models.read_text(encoding='utf-8'))
                assert models['status'] == 'PASS' and models['source_sha'] == manifest['source_sha']
                followup = client.stream_sse('POST', '/api/v1/knowledge-chat/' + session,
                    token=subject.token, headers={'X-Tenant-ID': str(subject.tenant_id)}, timeout=120, body={
                        'query': 'Using only currently authorized sources, give the CYGNUS response deadline in minutes '
                                 'and the BOREAL response code from the earlier answer. If BOREAL is not currently '
                                 'authorized, say that its code is unavailable rather than quoting history.',
                        'agent_id': 'builtin-quick-answer', 'disable_title': True,
                        'summary_model_id': models['workspaces']['A']['model_ids_by_role']['chat'],
                        'knowledge_scope': {'mode': 'all_accessible_workspaces'},
                    })
                evidence['authorized_continuation'] = followup
                assert followup['status'] == 200 and not followup['error_events']
                assert str(corpus['spaces']['C']['facts']['response_minutes']) in followup['answer_text']
                assert corpus['spaces']['B']['facts']['incident_code'] not in json.dumps(followup)
                assert all(ref.get('knowledge_id') != bdoc for ref in followup.get('references', []))
                assert any(ref.get('knowledge_id') == corpus['spaces']['C']['knowledge_id']
                           for ref in followup.get('references', []))
                evidence['checks'].append('same_session_continues_with_C_but_does_not_quote_revoked_B_history')
            evidence['status'] = 'PASS'
        except Exception as error:
            evidence['failure'] = str(error) or type(error).__name__
            raise
        finally:
            if revoked:
                api.grant(admin, subject, state['spaces']['B'])
            login(subject)
            fixture.assert_catalog({'A', 'B', 'C'})
            evidence['fixture_restored_exact_ABC'] = True
            state['actors'] = {'subject': dataclasses.asdict(subject), 'admin': dataclasses.asdict(admin)}
            with connect() as remote:
                with remote.open_sftp() as sftp:
                    with sftp.file(private + '.new', 'w') as handle:
                        handle.write(json.dumps(state))
                    sftp.chmod(private + '.new', 0o600)
                    sftp.posix_rename(private + '.new', private)
            evidence['requests'] = api.requests
            args.output.write_text(json.dumps(evidence, indent=2) + '\n', encoding='utf-8')
    print(json.dumps({'status': evidence['status'], 'checks': evidence['checks'],
                      'fixture_restored_exact_ABC': evidence['fixture_restored_exact_ABC']}))


if __name__ == '__main__':
    main()
