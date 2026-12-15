"""Exercise live HTTP membership/admission boundaries on the verified fixture.

This metadata/admission receipt does not certify model answers or Portal content.
Credentials are read from the fixture's private remote file into memory only.
"""
import argparse
import json
from pathlib import Path

from office_test_remote import connect
from web_workspace_http_fixtures import FixtureActor, FourSpaceFixture, open_verified_fixture_api


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--manifest', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    manifest = json.loads(args.manifest.read_text(encoding='utf-8'))
    private = manifest['remote_dir'] + '/root-fixture-private.json'
    with open_verified_fixture_api(manifest) as api:
        with connect() as client:
            with client.open_sftp() as sftp, sftp.file(private) as handle:
                state = json.loads(handle.read())
        if not state['fixture_ready'] or state['source_sha'] != manifest['source_sha']:
            raise ValueError('Fixture/source mismatch')
        subject = FixtureActor(**state['actors']['subject'])
        admin = FixtureActor(**state['actors']['admin'])
        def login(actor):
            fresh = api.login(actor.email, actor.password)
            actor.token, actor.refresh_token, actor.tenant_id = fresh.token, fresh.refresh_token, fresh.tenant_id

        login(subject)
        login(admin)
        fixture = FourSpaceFixture(api, admin, subject, state['spaces'], state['prefix'])
        passed = []
        fixture.assert_catalog({'A', 'B', 'C'})
        passed.append('catalog_exact_ABC_and_no_D_metadata')
        created = api.request('POST', '/api/v1/sessions', {'title': 'Scope admission proof'}, subject)
        data = created.get('data') or {}
        session = data.get('id') or (data.get('session') or {}).get('id')
        if not session:
            raise RuntimeError('Live session creation returned no ID')

        def denied_scope(tenant, label):
            error = api.request('POST', '/api/v1/knowledge-chat/' + session, {
                'query': 'Controlled authorization-only test',
                'knowledge_scope': {'mode': 'selected', 'tenant_ids': [tenant]},
            }, subject, expected=(403,))
            if fixture.prefix + '-D' in json.dumps(error):
                raise AssertionError('Forbidden admission disclosed non-member metadata')
            passed.append(label)

        try:
            denied_scope(fixture.spaces['D'], 'forged_nonmember_D_scope_rejected_403')
            api.request('POST', '/api/v1/knowledge-chat/' + session, {
                'query': 'Controlled empty-scope test',
                'knowledge_scope': {'mode': 'selected', 'tenant_ids': []},
            }, subject, expected=(400,))
            passed.append('empty_selected_rejected_400')
            try:
                api.grant(admin, subject, fixture.spaces['D'])
                fixture.assert_catalog({'A', 'B', 'C', 'D'})
                passed.append('live_D_grant_visible_without_relogin')
            finally:
                api.revoke(admin, subject, fixture.spaces['D'])
            api.request('GET', '/api/v1/sessions/knowledge-scope/catalog', actor=subject, expected=(401,))
            passed.append('D_revocation_invalidates_existing_token_401')
            login(subject)
            fixture.assert_catalog({'A', 'B', 'C'})
            denied_scope(fixture.spaces['D'], 'D_still_rejected_after_fresh_login_403')
            try:
                api.revoke(admin, subject, fixture.spaces['B'])
                api.request('GET', '/api/v1/sessions/knowledge-scope/catalog', actor=subject, expected=(401,))
                passed.append('B_revocation_invalidates_existing_token_401')
                login(subject)
                fixture.assert_catalog({'A', 'C'})
                denied_scope(fixture.spaces['B'], 'live_B_revocation_excluded_and_rejected_403')
            finally:
                api.grant(admin, subject, fixture.spaces['B'])
            fixture.assert_catalog({'A', 'B', 'C'})
            passed.append('fixture_restored_exact_ABC')
        finally:
            login(subject)
            api.request('DELETE', '/api/v1/sessions/' + session, actor=subject)
            import dataclasses
            state['actors'] = {'admin': dataclasses.asdict(admin), 'subject': dataclasses.asdict(subject)}
            with connect() as client:
                with client.open_sftp() as sftp:
                    with sftp.file(private + '.new', 'w') as handle:
                        handle.write(json.dumps(state))
                    sftp.chmod(private + '.new', 0o600)
                    sftp.posix_rename(private + '.new', private)
        receipt = fixture.safe_summary()
        receipt.update(status='PASS', passed=passed, knowledge_answer_verified=False,
                       portal_public_knowledge_verified=False, live_http=True)
        args.output.parent.mkdir(parents=True, exist_ok=True)
        args.output.write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf-8')
        print(json.dumps({'status': 'PASS', 'passed': passed, 'model_qa_verified': False}))


if __name__ == '__main__':
    main()
