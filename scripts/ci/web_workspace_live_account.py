"""Exercise account deactivation on the controlled subject, then restore it.

Run only in an exclusive fixture window: this intentionally revokes the
subject's sessions. The administrator and unrelated accounts are untouched.
"""
import argparse
import dataclasses
import json
from pathlib import Path
from urllib.parse import quote

from cross_workspace_live_common import LiveHTTPClient
from office_test_remote import connect
from web_workspace_http_fixtures import FixtureActor, FourSpaceFixture, open_verified_fixture_api


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--manifest', type=Path, required=True)
    parser.add_argument('--answer', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    parser.add_argument('--exclusive-fixture-window', action='store_true', required=True)
    args = parser.parse_args()
    manifest = json.loads(args.manifest.read_text(encoding='utf-8'))
    answer = json.loads(args.answer.read_text(encoding='utf-8'))
    assert answer['status'] == 'PASS' and answer['source_sha'] == manifest['source_sha']
    receipt = {'status': 'FAIL', 'source_sha': manifest['source_sha'], 'checks': []}
    args.output.parent.mkdir(parents=True, exist_ok=True)
    with open_verified_fixture_api(manifest) as api:
        private = manifest['remote_dir'] + '/root-fixture-private.json'
        with connect() as remote:
            with remote.open_sftp() as sftp, sftp.file(private) as handle:
                state = json.loads(handle.read())
        original = FixtureActor(**state['actors']['subject'])
        original_admin = FixtureActor(**state['actors']['admin'])
        assert state['fixture_ready'] and state['source_sha'] == manifest['source_sha']
        assert original.user_id != original_admin.user_id and original.email.startswith(state['prefix'] + '-reader@')
        subject = api.login(original.email, original.password)
        admin = api.login(original_admin.email, original_admin.password)
        fixture = FourSpaceFixture(api, admin, subject, state['spaces'], state['prefix'])
        def user():
            rows = api.request('GET', '/api/v1/system/admin/users?q=' + quote(subject.email), actor=admin)['users']
            matches = [row for row in rows if row['id'] == subject.user_id]
            assert len(matches) == 1 and matches[0]['is_system_admin'] is False
            return matches[0]
        try:
            fixture.assert_catalog({'A', 'B', 'C'})
            current = user()
            assert current['is_active']
            api.request('POST', '/api/v1/system/admin/users/status', {'user_id': subject.user_id,
                'is_active': False, 'expected_updated_at': current['updated_at']}, admin)
            assert user()['is_active'] is False
            receipt['checks'].append('real_admin_API_deactivates_ordinary_subject')
            api.request('GET', '/api/v1/sessions/knowledge-scope/catalog', actor=subject, expected=(401,))
            api.request('GET', '/api/v1/messages/' + answer['session_id'] + '/load', actor=subject, expected=(401,))
            api.request('POST', '/api/v1/auth/login', {'email': subject.email, 'password': subject.password}, expected=(401, 403))
            receipt['checks'].append('disabled_account_catalog_history_and_fresh_login_denied')
            client = LiveHTTPClient(api.origin, [subject.token, subject.password])
            replay = client.stream_sse('GET', '/api/v1/sessions/continue-stream/' + answer['session_id'] +
                '?message_id=' + answer['assistant_history'][0]['id'], token=subject.token,
                headers={'X-Tenant-ID': str(subject.tenant_id)}, timeout=15)
            assert replay['status'] == 401 and not replay.get('answer_text')
            receipt['checks'].append('disabled_account_cannot_replay_completed_SSE')
            receipt['status'] = 'PASS'
        except Exception as error:
            receipt['failure'] = str(error) or type(error).__name__
            raise
        finally:
            # A lost response is not proof that the status mutation failed.
            # Always read live state and restore this exact fixture account.
            current = user()
            if not current['is_active']:
                api.request('POST', '/api/v1/system/admin/users/status', {'user_id': subject.user_id,
                    'is_active': True, 'expected_updated_at': current['updated_at']}, admin)
            subject = api.login(original.email, original.password)
            fixture.subject = subject
            fixture.assert_catalog({'A', 'B', 'C'})
            receipt['subject_restored_active_exact_ABC'] = True
            state['actors'] = {'subject': dataclasses.asdict(subject), 'admin': dataclasses.asdict(admin)}
            with connect() as remote:
                with remote.open_sftp() as sftp:
                    with sftp.file(private + '.new', 'w') as handle:
                        handle.write(json.dumps(state))
                    sftp.chmod(private + '.new', 0o600)
                    sftp.posix_rename(private + '.new', private)
            receipt['requests'] = api.requests
            args.output.write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf-8')
    print(json.dumps({'status': receipt['status'], 'checks': receipt['checks'],
                      'subject_restored_active_exact_ABC': True}))


if __name__ == '__main__':
    main()
