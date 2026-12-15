"""Revalidate existing fixtures after an exact-main image refresh.

Reads live owner APIs and checks original file hashes. Creates new validation
receipts without copying old test PASS results. Only remote private fixture
metadata/tokens are atomically rebound; models, knowledge and grants are intact.
"""
import argparse
import copy
import dataclasses
import datetime
import hashlib
import json
from pathlib import Path, PurePosixPath
import uuid

from cross_workspace_live_browser import verify_stack_and_get_provenance
from cross_workspace_live_common import LiveHTTPClient
from office_test_remote import connect
from web_workspace_http_fixtures import FixtureActor, FourSpaceFixture, open_verified_fixture_api


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--manifest', type=Path, required=True)
    parser.add_argument('--prior-corpus', type=Path, required=True)
    parser.add_argument('--prior-models', type=Path, required=True)
    parser.add_argument('--prior-derived', type=Path, required=True)
    parser.add_argument('--output-dir', type=Path, required=True)
    args = parser.parse_args()
    manifest = json.loads(args.manifest.read_text(encoding='utf-8'))
    original = {name: json.loads(path.read_text(encoding='utf-8')) for name, path in (
        ('corpus', args.prior_corpus), ('models', args.prior_models), ('derived', args.prior_derived))}
    source = manifest['source_sha']
    origin = manifest['fixture_origin_source_sha']
    predecessor = manifest.get('previous_backend_source_sha', origin)
    directory = PurePosixPath(manifest['remote_dir'])
    assert str(directory.parent) == '/mnt/sata0/knowhub-feishu-v2-builds' and directory.name == manifest['project']
    assert source == manifest['backend_source_sha'] == manifest['frontend_source_sha'] and source != origin
    assert manifest['fixture_revalidation_required'] is True
    assert predecessor != source
    assert all(row['status'] == 'PASS' and row['source_sha'] == predecessor for row in original.values())
    provenance = verify_stack_and_get_provenance(manifest)
    assert provenance['app']['image_revision_label'] == provenance['frontend']['image_revision_label'] == source
    args.output_dir.mkdir(parents=True, exist_ok=True)
    if any(args.output_dir.iterdir()):
        raise ValueError('Use a new output directory; preserve previous fixture validation evidence')
    now = datetime.datetime.now(datetime.timezone.utc).isoformat()
    common = {'status': 'IN_PROGRESS', 'source_sha': source, 'fixture_origin_source_sha': origin,
              'predecessor_source_sha': predecessor,
              'evidence_kind': 'live revalidation of existing fixtures, not creation or old QA replay',
              'validated_at_utc': now, 'new_model_gateway_probes': 0, 'knowledge_qa_verified': False}
    models = dict(common, workspaces={})
    corpus = dict(common, spaces={})
    report = dict(common, checks=[], provenance=provenance, private_metadata_rebound=False)

    def save(name, data):
        (args.output_dir / name).write_text(json.dumps(data, indent=2) + '\n', encoding='utf-8')

    with open_verified_fixture_api(manifest) as api:
        private = manifest['remote_dir'] + '/root-fixture-private.json'
        with connect() as client:
            with client.open_sftp() as sftp, sftp.file(private) as handle:
                raw_private = handle.read()
                assert sftp.stat(private).st_mode & 0o077 == 0
                assert sftp.stat(manifest['remote_dir']).st_mode & 0o077 == 0
        state = json.loads(raw_private)
        assert state['fixture_ready'] and state['source_sha'] in (source, predecessor)
        actor = FixtureActor(**state['actors']['subject'])
        admin = FixtureActor(**state['actors']['admin'])
        subject = api.login(actor.email, actor.password)
        admin = api.login(admin.email, admin.password)
        fixture = FourSpaceFixture(api, admin, subject, state['spaces'], state['prefix'])
        try:
            fixture.assert_catalog({'A', 'B', 'C'})
            report['checks'].append('ordinary_subject_live_catalog_remains_exact_ABC')
            for space in ('A', 'B', 'C', 'D'):
                owner = subject if space == 'A' else admin
                api.switch(owner, state['spaces'][space])
                expected = original['models']['workspaces'][space]
                rows = api.request('GET', '/api/v1/models', actor=owner)['data']
                by_id = {row['id']: row for row in rows}
                validated = []
                for entry in expected['models']:
                    live = by_id[entry['id']]
                    assert int(live['tenant_id']) == state['spaces'][space]
                    assert live['type'] == entry['type'] and live['name'] == entry['name']
                    assert live['status'] == 'active'
                    dimension = int(((live.get('parameters') or {}).get('embedding_parameters') or {}).get('dimension') or 0)
                    assert dimension == int(entry.get('dimension') or 0)
                    validated.append(dict({key: entry[key] for key in ('id', 'name', 'type', 'role', 'dimension')},
                                          space=space, tenant_id=state['spaces'][space], status='active', source=live['source']))
                models['workspaces'][space] = {'tenant_id': state['spaces'][space], 'models': validated,
                    'model_ids_by_role': dict(expected['model_ids_by_role'])}
                entry = original['corpus']['spaces'][space]
                live = api.request('GET', '/api/v1/knowledge/' + entry['knowledge_id'], actor=owner)['data']
                assert int(live['tenant_id']) == state['spaces'][space]
                assert live['knowledge_base_id'] == entry['knowledge_base_id']
                assert live['parse_status'] == 'completed' and live['enable_status'] == 'enabled'
                preview = LiveHTTPClient(api.origin, [owner.token, owner.password]).request_raw(
                    'GET', '/api/v1/knowledge/' + entry['knowledge_id'] + '/preview', token=owner.token,
                    headers={'X-Tenant-ID': str(owner.tenant_id)})
                assert preview['status'] == 200 and preview['sha256'] == entry['content_sha256']
                corpus['spaces'][space] = copy.deepcopy(entry)
                corpus['spaces'][space]['revalidated_updated_at'] = live['updated_at']
                report['checks'].append('live_model_owner_dimension_and_document_hash_' + space)
            api.switch(admin, state['spaces']['B'])
            derived = copy.deepcopy(original['derived']['derived'])
            for name, hash_key in (('xlsx', 'generated_sha256'), ('markdown', 'generated_md_sha256')):
                entry = derived[name]
                live = api.request('GET', '/api/v1/knowledge/' + entry['knowledge_id'], actor=admin)['data']
                assert int(live['tenant_id']) == state['spaces']['B']
                assert live['knowledge_base_id'] == entry['knowledge_base_id']
                assert live['parse_status'] == 'completed' and live['enable_status'] == 'enabled'
                preview = LiveHTTPClient(api.origin, [admin.token, admin.password]).request_raw(
                    'GET', '/api/v1/knowledge/' + entry['knowledge_id'] + '/preview', token=admin.token,
                    headers={'X-Tenant-ID': str(admin.tenant_id)})
                assert preview['status'] == 200 and preview['sha256'] == entry[hash_key]
                report['checks'].append('existing_derived_' + name + '_live_owner_and_bytes_revalidated')
            api.switch(subject, state['spaces']['A'])
            fixture.assert_catalog({'A', 'B', 'C'})
            rebound = copy.deepcopy(state)
            rebound.update(source_sha=source, fixture_origin_source_sha=origin, revalidated_at_utc=now,
                           actors={'subject': dataclasses.asdict(subject), 'admin': dataclasses.asdict(admin)})
            with connect() as client:
                with client.open_sftp() as sftp:
                    with sftp.file(private) as handle:
                        assert handle.read() == raw_private, 'Fixture changed concurrently; refusing metadata rebind'
                    temporary = private + '.main-' + uuid.uuid4().hex[:12]
                    with sftp.file(temporary, 'wx') as handle:
                        sftp.chmod(temporary, 0o600)
                        handle.write(json.dumps(rebound))
                    sftp.posix_rename(temporary, private)
            report['private_metadata_rebound'] = True
            models['status'] = corpus['status'] = report['status'] = 'PASS'
            fresh_derived = dict(common, status='IN_PROGRESS', derived=derived, operations=[], checks=[],
                                 limitations=['Existing ingestion reused; new QA/source checks have not run yet.'],
                                 model_attempts=[], stages_completed=[])
            save('models.json', models)
            save('corpus.json', corpus)
            derived_dir = args.output_dir / 'derived'
            derived_dir.mkdir()
            (derived_dir / 'receipt.json').write_text(json.dumps(fresh_derived, indent=2) + '\n', encoding='utf-8')
            refreshed = dict(manifest, fixture_revalidation_required=False, final_acceptance_passed=False)
            save('stack-manifest.json', refreshed)
        except Exception as error:
            report.update(status='FAIL', failure=str(error) or type(error).__name__)
            raise
        finally:
            report['requests'] = api.requests
            save('fixture-revalidation.json', report)
    print(json.dumps({'status': report['status'], 'checks': report['checks'], 'knowledge_qa_verified': False}))


if __name__ == '__main__':
    main()
