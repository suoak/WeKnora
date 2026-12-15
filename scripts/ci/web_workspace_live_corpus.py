"""Create controlled fictional knowledge through the isolated app's real APIs.

Only the existing task fixture is used. Actor credentials remain in memory;
the resulting corpus manifest contains synthetic facts and public object IDs.
"""
import argparse
import dataclasses
import hashlib
import json
from pathlib import Path
import time

from office_test_remote import connect
from web_workspace_http_fixtures import FixtureActor, FourSpaceFixture, open_verified_fixture_api


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--manifest', type=Path, required=True)
    parser.add_argument('--models', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    manifest = json.loads(args.manifest.read_text(encoding='utf-8'))
    model_receipt = json.loads(args.models.read_text(encoding='utf-8'))
    if model_receipt.get('status') != 'PASS' or model_receipt['source_sha'] != manifest['source_sha']:
        raise ValueError('Verified model/source receipt required')
    models = {}
    for space, workspace in model_receipt['workspaces'].items():
        for row in workspace['models']:
            if row['space'] != space or row['tenant_id'] != workspace['tenant_id']:
                raise ValueError('Model receipt owner mismatch')
            models[(space, row['role'])] = row
    if len(models) != 8:
        raise ValueError('Expected eight verified workspace model bindings')
    args.output.parent.mkdir(parents=True, exist_ok=True)
    receipt = json.loads(args.output.read_text(encoding='utf-8')) if args.output.is_file() else {
        'status': 'IN_PROGRESS', 'source_sha': manifest['source_sha'], 'spaces': {},
        'fictional_business_fixture': True, 'portal_public_verified': False, 'knowledge_qa_verified': False,
    }
    if receipt['source_sha'] != manifest['source_sha']:
        raise ValueError('Corpus source mismatch')

    def save():
        args.output.write_text(json.dumps(receipt, indent=2, ensure_ascii=False) + '\n', encoding='utf-8')

    with open_verified_fixture_api(manifest) as api:
        with connect() as client:
            with client.open_sftp() as sftp, sftp.file(manifest['remote_dir'] + '/root-fixture-private.json') as handle:
                state = json.loads(handle.read())
        if not state['fixture_ready'] or state['source_sha'] != manifest['source_sha']:
            raise ValueError('Live fixture/source mismatch')
        original_subject = FixtureActor(**state['actors']['subject'])
        original_admin = FixtureActor(**state['actors']['admin'])
        subject = api.login(original_subject.email, original_subject.password)
        admin = api.login(original_admin.email, original_admin.password)
        fixture = FourSpaceFixture(api, admin, subject, state['spaces'], state['prefix'])
        fixture.assert_catalog({'A', 'B', 'C'})
        projects = {'A': 'AURORA', 'B': 'BOREAL', 'C': 'CYGNUS', 'D': 'DRACO'}
        minutes = {'A': 17, 'B': 29, 'C': 43, 'D': 73}
        days = {'A': 31, 'B': 47, 'C': 59, 'D': 79}
        try:
            for space in ('A', 'B', 'C', 'D'):
                tenant = state['spaces'][space]
                actor = subject if space == 'A' else dataclasses.replace(admin)
                api.switch(actor, tenant)
                kb_name = state['prefix'] + '-business-' + space
                facts = {
                    'project': projects[space], 'response_minutes': minutes[space], 'audit_cycle_days': days[space],
                    'incident_code': 'KH-' + space + '-' + hashlib.sha256(
                        (state['prefix'] + ':controlled-business:' + space).encode()).hexdigest()[:16].upper(),
                }
                text = (
                    '# ' + projects[space] + ' operations policy\n\n'
                    'This is fictional controlled KnowHub acceptance knowledge, not a real credential or business rule.\n'
                    f"Project {projects[space]} is managed in workspace {space}.\n"
                    f"The incident response code is {facts['incident_code']}.\n"
                    f"The incident response deadline is {minutes[space]} minutes.\n"
                    f"The audit cycle is {days[space]} days.\n"
                    'When answering an operations-policy question, cite this policy as evidence.\n'
                )
                entry = receipt['spaces'].setdefault(space, {
                    'tenant_id': tenant, 'knowledge_base_name': kb_name, 'facts': facts,
                    'content_sha256': hashlib.sha256(text.encode()).hexdigest(),
                    'embedding_dimension': 1536 if space == 'C' else 1024,
                    'indexing_strategy': {'vector_enabled': True, 'keyword_enabled': space != 'C',
                                          'wiki_enabled': False, 'graph_enabled': False},
                })
                if 'knowledge_base_id' not in entry:
                    stores = api.request('GET', '/api/v1/vector-stores', actor=actor).get('data') or []
                    if isinstance(stores, dict):
                        stores = stores.get('items') or stores.get('stores') or []
                    postgres = [row for row in stores if row.get('engine_type') == 'postgres' and
                                str(row.get('id', '')).startswith('__env_')]
                    if len(postgres) != 1:
                        raise RuntimeError('Expected one configured PostgreSQL environment store')
                    entry['vector_store_id'] = postgres[0]['id']
                    listed = api.request('GET', '/api/v1/knowledge-bases', actor=actor).get('data') or []
                    if isinstance(listed, dict):
                        listed = listed.get('items') or listed.get('knowledge_bases') or []
                    matches = [row for row in listed if row.get('name') == kb_name and int(row['tenant_id']) == tenant]
                    if matches:
                        kb = matches[0]
                    else:
                        embedding_role = 'embedding_incompatible' if space == 'C' else 'embedding_compatible'
                        kb = api.request('POST', '/api/v1/knowledge-bases', {
                            'name': kb_name, 'type': 'document',
                            'embedding_model_id': models[(space, embedding_role)]['id'],
                            'summary_model_id': models[(space, 'chat')]['id'],
                            # Virtual environment stores are selected by an absent binding;
                            # explicit bindings accept only tenant-owned UUID store IDs.
                            'indexing_strategy': entry['indexing_strategy'],
                            'chunking_config': {'chunk_size': 1024, 'chunk_overlap': 64},
                        }, actor)['data']
                    if int(kb.get('tenant_id') or 0) != tenant:
                        raise AssertionError('Knowledge base owner mismatch')
                    entry['knowledge_base_id'] = kb['id']
                    entry['vector_store_binding'] = kb.get('vector_store_id')
                    entry['vector_store_source'] = 'env'
                    save()
                if 'knowledge_id' not in entry:
                    knowledge = api.request('POST', '/api/v1/knowledge-bases/' + entry['knowledge_base_id'] +
                                            '/knowledge/manual', {
                                                'title': projects[space] + ' controlled operations policy',
                                                'content': text, 'status': 'publish', 'channel': 'web',
                                            }, actor)['data']
                    if int(knowledge.get('tenant_id') or 0) != tenant:
                        raise AssertionError('Knowledge document owner mismatch')
                    entry['knowledge_id'] = knowledge['id']
                    save()
                deadline = time.monotonic() + 180
                while True:
                    knowledge = api.request('GET', '/api/v1/knowledge/' + entry['knowledge_id'], actor=actor)['data']
                    status = knowledge.get('parse_status')
                    entry.update(parse_status=status, enable_status=knowledge.get('enable_status'),
                                 updated_at=knowledge.get('updated_at'))
                    save()
                    if status == 'completed':
                        break
                    if status in ('failed', 'error', 'cancelled') or time.monotonic() > deadline:
                        raise RuntimeError('Controlled indexing did not complete for workspace ' + space)
                    time.sleep(0.5)
                print(json.dumps({'indexed_space': space, 'tenant_id': tenant,
                                  'knowledge_base_id': entry['knowledge_base_id'],
                                  'knowledge_id': entry['knowledge_id'],
                                  'embedding_dimension': entry['embedding_dimension']}), flush=True)
            fixture.assert_catalog({'A', 'B', 'C'})
            receipt.update(status='PASS', requests=api.requests,
                           manifest_path=str(args.manifest), source_image_id=api.provenance['image_id'])
            receipt.pop('failure', None)
        except Exception as error:
            receipt.update(status='FAIL', failure=str(error), requests=api.requests)
            raise
        finally:
            save()
    print(json.dumps({'status': receipt['status'], 'indexed_spaces': list(receipt['spaces'])}))


if __name__ == '__main__':
    main()
