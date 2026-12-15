"""Check real message-bound manual originals and previews by byte hash."""
import argparse
import json
from pathlib import Path

from cross_workspace_live_common import LiveHTTPClient
from office_test_remote import connect
from web_workspace_http_fixtures import FixtureActor, open_verified_fixture_api


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--manifest', type=Path, required=True)
    parser.add_argument('--corpus', type=Path, required=True)
    parser.add_argument('--answer', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    manifest = json.loads(args.manifest.read_text(encoding='utf-8'))
    corpus = json.loads(args.corpus.read_text(encoding='utf-8'))
    answer = json.loads(args.answer.read_text(encoding='utf-8'))
    assert corpus['status'] == answer['status'] == 'PASS'
    session = answer['session_id']
    message = answer['assistant_history'][0]['id']
    receipt = {'status': 'FAIL', 'source_sha': manifest['source_sha'], 'byte_checks': []}
    with open_verified_fixture_api(manifest) as api:
        with connect() as remote:
            with remote.open_sftp() as sftp, sftp.file(manifest['remote_dir'] + '/root-fixture-private.json') as handle:
                state = json.loads(handle.read())
        original = FixtureActor(**state['actors']['subject'])
        actor = api.login(original.email, original.password)
        client = LiveHTTPClient(api.origin, [actor.token, actor.password])
        for space in 'ABC':
            row = corpus['spaces'][space]
            base = '/api/v1/sessions/' + session + '/messages/' + message + '/knowledge/' + row['knowledge_id']
            preview = client.request_raw('GET', base + '/preview', token=actor.token,
                                         headers={'X-Tenant-ID': str(actor.tenant_id)})
            receipt['byte_checks'].append({'space': space, 'action': 'preview', **preview})
            assert preview['status'] == 200 and preview['sha256'] == row['content_sha256']
            download = client.request_raw('GET', base + '/download', token=actor.token,
                                          headers={'X-Tenant-ID': str(actor.tenant_id)})
            receipt['byte_checks'].append({'space': space, 'action': 'download', **download})
            if space == 'A':
                assert download['status'] == 200 and download['sha256'] == row['content_sha256']
            else:
                assert download['status'] == 403
        receipt['status'] = 'PASS'
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf-8')
    print(json.dumps({'status': receipt['status'], 'byte_checks': len(receipt['byte_checks'])}))


if __name__ == '__main__':
    main()
