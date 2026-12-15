"""Check real deletion of a new empty workspace using a separate test actor.

No model calls or original fixture membership changes. The new actor is
deactivated afterward through the existing administrator's versioned API.
"""
import argparse
import json
from pathlib import Path
from urllib.parse import quote
import uuid

from office_test_remote import connect
from web_workspace_http_fixtures import FixtureActor, open_verified_fixture_api


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--manifest', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    manifest = json.loads(args.manifest.read_text(encoding='utf-8'))
    receipt = {'status': 'IN_PROGRESS', 'source_sha': manifest['source_sha'],
               'kind': 'real empty workspace lifecycle and admission, no source-backed QA',
               'model_calls': 0, 'checks': []}
    args.output.parent.mkdir(parents=True, exist_ok=True)

    def save():
        args.output.write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf-8')

    with open_verified_fixture_api(manifest) as api:
        with connect() as remote:
            with remote.open_sftp() as sftp, sftp.file(manifest['remote_dir'] + '/root-fixture-private.json') as handle:
                state = json.loads(handle.read())
        assert state['fixture_ready'] and state['source_sha'] == manifest['source_sha']
        admin_original = FixtureActor(**state['actors']['admin'])
        admin = api.login(admin_original.email, admin_original.password)
        label = 'space-lifecycle-' + uuid.uuid4().hex[:12]
        actor = None
        extra = None
        deleted = False
        try:
            actor = api.register(label, label + '@example.invalid')
            home = actor.tenant_id
            assert home not in set(state['spaces'].values()) and actor.user_id != admin.user_id
            receipt.update(actor_id=actor.user_id, home_tenant_id=home)
            save()
            extra = api.create_space(actor, label + '-empty')
            assert extra != home and extra not in set(state['spaces'].values())
            receipt['new_empty_tenant_id'] = extra
            save()
            actor = api.login(actor.email, actor.password)
            assert {int(row['tenant_id']) for row in api.catalog(actor)} == {home, extra}
            receipt['checks'].append('new_actor_sees_exactly_its_real_home_and_new_owned_space')
            api.switch(actor, extra)
            api.request('DELETE', '/api/v1/tenants/' + str(extra), actor=actor)
            deleted = True
            receipt['empty_space_deleted_via_real_owner_API'] = True
            save()
            # Login resolves the actor's remaining real home; do not synthesize
            # a Caller, switch header or membership after the old space dies.
            actor = api.login(actor.email, actor.password)
            assert actor.tenant_id == home
            assert {int(row['tenant_id']) for row in api.catalog(actor)} == {home}
            receipt['checks'].append('deleted_space_excluded_after_fresh_login_and_remaining_home_preserved')
            session = api.request('POST', '/api/v1/sessions', {'title': label}, actor)['data']['id']
            api.request('POST', '/api/v1/knowledge-chat/' + session, {
                'query': 'Deleted workspace admission test; no model call should occur.',
                'knowledge_scope': {'mode': 'selected', 'tenant_ids': [extra]},
                'disable_title': True,
            }, actor, expected=(403,))
            receipt['checks'].append('client_selected_deleted_space_rejected_403_before_model_or_SSE')
            receipt['status'] = 'PASS'
        except Exception as error:
            receipt.update(status='FAIL', failure=str(error) or type(error).__name__)
            raise
        finally:
            if actor:
                if extra and not deleted:
                    try:
                        actor = api.login(actor.email, actor.password)
                        api.switch(actor, extra)
                        api.request('DELETE', '/api/v1/tenants/' + str(extra), actor=actor)
                        receipt['cleanup_empty_space_deleted'] = True
                    except Exception as error:
                        receipt['space_cleanup_error'] = str(error) or type(error).__name__
                try:
                    users = api.request('GET', '/api/v1/system/admin/users?q=' + quote(actor.email), actor=admin)['users']
                    matches = [row for row in users if row['id'] == actor.user_id]
                    assert len(matches) == 1 and matches[0]['is_system_admin'] is False
                    if matches[0]['is_active']:
                        api.request('POST', '/api/v1/system/admin/users/status', {
                            'user_id': actor.user_id, 'is_active': False,
                            'expected_updated_at': matches[0]['updated_at'],
                        }, admin)
                    receipt['new_test_actor_deactivated'] = True
                except Exception as error:
                    receipt['actor_cleanup_error'] = str(error) or type(error).__name__
                    receipt['status'] = 'FAIL'
            receipt['requests'] = api.requests
            save()
    print(json.dumps({'status': receipt['status'], 'checks': receipt['checks'],
                      'new_empty_tenant_id': extra, 'new_test_actor_deactivated': receipt.get('new_test_actor_deactivated')}))
    raise SystemExit(0 if receipt['status'] == 'PASS' else 1)


if __name__ == '__main__':
    main()
