"""Temporarily grant D, prove real all-space recall, then revoke and reauthorize.

An exclusive fixture window is required because revocation expires the subject's
tokens. Only the controlled D membership is modified, with live-state cleanup.
"""
import argparse
import dataclasses
import json
from pathlib import Path
import subprocess
import sys

from office_test_remote import connect
from web_workspace_http_fixtures import FixtureActor, FourSpaceFixture, open_verified_fixture_api


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--manifest', type=Path, required=True)
    parser.add_argument('--corpus', type=Path, required=True)
    parser.add_argument('--models', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    parser.add_argument('--exclusive-fixture-window', action='store_true', required=True)
    args = parser.parse_args()
    manifest = json.loads(args.manifest.read_text(encoding='utf-8'))
    receipt = {'status': 'FAIL', 'source_sha': manifest['source_sha'], 'checks': []}
    args.output.parent.mkdir(parents=True, exist_ok=True)
    with open_verified_fixture_api(manifest) as api:
        private = manifest['remote_dir'] + '/root-fixture-private.json'
        with connect() as remote:
            with remote.open_sftp() as sftp, sftp.file(private) as handle:
                state = json.loads(handle.read())
        assert state['fixture_ready'] and state['source_sha'] == manifest['source_sha']
        original = FixtureActor(**state['actors']['subject'])
        original_admin = FixtureActor(**state['actors']['admin'])
        subject = api.login(original.email, original.password)
        admin = api.login(original_admin.email, original_admin.password)
        fixture = FourSpaceFixture(api, admin, subject, state['spaces'], state['prefix'])
        def refresh_subject():
            nonlocal subject
            subject = api.login(original.email, original.password)
            fixture.subject = subject
        def save_private():
            state['actors'] = {'subject': dataclasses.asdict(subject), 'admin': dataclasses.asdict(admin)}
            with connect() as remote:
                with remote.open_sftp() as sftp:
                    with sftp.file(private + '.new', 'w') as handle:
                        handle.write(json.dumps(state))
                    sftp.chmod(private + '.new', 0o600)
                    sftp.posix_rename(private + '.new', private)
        fixture.assert_catalog({'A', 'B', 'C'})
        answer = None
        try:
            api.grant(admin, subject, state['spaces']['D'])
            fixture.assert_catalog({'A', 'B', 'C', 'D'})
            receipt['checks'].append('live_D_membership_addition_expands_catalog_without_switching_A')
            refresh_subject()
            save_private()
            runner = Path(__file__).with_name('web_workspace_live_answers.py')
            result = subprocess.run([sys.executable, str(runner), '--manifest', str(args.manifest),
                '--corpus', str(args.corpus), '--models', str(args.models), '--output', str(args.output.parent),
                '--case', 'granted', '--reasoning-effort', 'off'], capture_output=True, timeout=210)
            receipt['answer_runner_exit_code'] = result.returncode
            answer_path = args.output.parent / 'granted.json'
            answer = json.loads(answer_path.read_text(encoding='utf-8')) if answer_path.is_file() else None
            assert result.returncode == 0 and answer and answer['status'] == 'PASS'
            receipt['session_id'] = answer['session_id']
            receipt['checks'].append('all_accessible_ABCD_returns_12_exact_facts_and_four_sources_with_A_model')
            receipt['status'] = 'PASS'
        except Exception as error:
            receipt['failure'] = str(error) or type(error).__name__
            raise
        finally:
            # Resolve live state even if the grant HTTP response was lost.
            refresh_subject()
            if any(row['tenant_id'] == state['spaces']['D'] for row in api.catalog(subject)):
                api.revoke(admin, subject, state['spaces']['D'])
            refresh_subject()
            fixture.assert_catalog({'A', 'B', 'C'})
            save_private()
            receipt['fixture_restored_exact_ABC'] = True
            if answer and answer.get('status') == 'PASS':
                history = api.request('GET', '/api/v1/messages/' + answer['session_id'] + '/load', actor=subject)
                row = next(row for row in history['data'] if row['id'] == answer['assistant_history'][0]['id'])
                assert not row.get('content') and not row.get('knowledge_references') and not row.get('agent_steps')
                receipt['checks'].append('D_revocation_withholds_the_previously_authorized_ABCD_answer')
            receipt['requests'] = api.requests
            args.output.write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf-8')
    print(json.dumps({'status': receipt['status'], 'checks': receipt['checks'],
                      'fixture_restored_exact_ABC': receipt['fixture_restored_exact_ABC']}))


if __name__ == '__main__':
    main()
