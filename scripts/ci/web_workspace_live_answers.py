"""Exercise real controlled cross-workspace answers without changing memberships."""
import argparse
import json
from pathlib import Path

from cross_workspace_live_common import LiveHTTPClient
from office_test_remote import connect
from web_workspace_http_fixtures import FixtureActor, open_verified_fixture_api


def validate_cited_source_owners(api, actor, session, message, references, tenant_ids):
    """Reauthorize every cited document, including other live fixture documents.

    Expected fact-source recall is checked separately. Additional citations are
    allowed only inside the requested workspace set and the completed message's
    server-verified evidence, never merely because they were returned by search.
    """
    owners = {}
    for reference in references:
        knowledge = reference.get('knowledge_id')
        if not knowledge:
            continue
        if knowledge not in owners:
            path = '/api/v1/sessions/' + session + '/messages/' + message + '/knowledge/' + knowledge
            owners[knowledge] = api.request('GET', path, actor=actor)['data']
        owner = owners[knowledge]
        assert owner['id'] == knowledge and int(owner['tenant_id']) in tenant_ids
        if reference.get('knowledge_base_id'):
            assert reference['knowledge_base_id'] == owner['knowledge_base_id']
        tenant = (reference.get('metadata') or {}).get('tenant_id')
        if tenant is not None:
            assert str(tenant) == str(owner['tenant_id'])
    return {key: {field: value[field] for field in ('id', 'tenant_id', 'knowledge_base_id')}
            for key, value in owners.items()}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--manifest', type=Path, required=True)
    parser.add_argument('--corpus', type=Path, required=True)
    parser.add_argument('--models', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    parser.add_argument('--case', choices=['all', 'current', 'selected', 'agent', 'granted'], default='all')
    parser.add_argument('--reuse-result', type=Path, help='Reauthorize recorded run history without another model call')
    parser.add_argument('--reasoning-effort', choices=['off', 'auto'])
    args = parser.parse_args()
    manifest = json.loads(args.manifest.read_text(encoding='utf-8'))
    corpus = json.loads(args.corpus.read_text(encoding='utf-8'))
    models = json.loads(args.models.read_text(encoding='utf-8'))
    assert corpus['status'] == models['status'] == 'PASS'
    assert corpus['source_sha'] == models['source_sha'] == manifest['source_sha']
    targets = {'all': 'ABC', 'current': 'A', 'selected': 'BC', 'agent': 'ABC', 'granted': 'ABCD'}[args.case]
    mode = {'all': 'all_accessible_workspaces', 'current': 'current_workspace',
            'selected': 'selected', 'agent': 'all_accessible_workspaces', 'granted': 'all_accessible_workspaces'}[args.case]
    names = [corpus['spaces'][space]['facts']['project'] for space in targets]
    query = ('What are the incident response code, response deadline in minutes, and audit cycle in days '
             'for each of these projects: ' + ', '.join(names) +
             '? Search the authorized knowledge, give each project separately, and cite the policy sources.')
    result = {'status': 'FAIL', 'source_sha': manifest['source_sha'], 'case': args.case,
              'expected_spaces': list(targets), 'query': query}
    args.output.mkdir(parents=True, exist_ok=True)
    with open_verified_fixture_api(manifest) as api:
        with connect() as remote:
            with remote.open_sftp() as sftp, sftp.file(manifest['remote_dir'] + '/root-fixture-private.json') as handle:
                state = json.loads(handle.read())
        original = FixtureActor(**state['actors']['subject'])
        actor = api.login(original.email, original.password)
        assert actor.tenant_id == state['spaces']['A']
        recorded = json.loads(args.reuse_result.read_text(encoding='utf-8')) if args.reuse_result else None
        if recorded:
            assert recorded['case'] == args.case and recorded['source_sha'] == manifest['source_sha']
        session = recorded['session_id'] if recorded else api.request('POST', '/api/v1/sessions', {
            'title': 'Controlled ' + args.case + ' scope'}, actor)['data']['id']
        result['session_id'] = session
        scope = {'mode': mode}
        if args.case == 'selected':
            scope['tenant_ids'] = [state['spaces'][space] for space in targets]
        chat_model = models['workspaces']['A']['model_ids_by_role']['chat']
        body = {'query': query, 'agent_id': 'builtin-smart-reasoning' if args.case == 'agent' else 'builtin-quick-answer',
                'summary_model_id': chat_model, 'disable_title': True, 'knowledge_scope': scope}
        if args.reasoning_effort:
            body['reasoning_effort'] = args.reasoning_effort
        result['reasoning_effort'] = recorded.get('reasoning_effort', 'agent_default') if recorded else (args.reasoning_effort or 'agent_default')
        client = LiveHTTPClient(api.origin, [actor.token, actor.password, actor.refresh_token])
        path = '/api/v1/' + ('agent-chat/' if args.case == 'agent' else 'knowledge-chat/') + session
        stream = recorded['stream'] if recorded else client.stream_sse('POST', path, token=actor.token,
                                   headers={'X-Tenant-ID': str(actor.tenant_id)}, timeout=180, body=body)
        result['reused_recorded_model_run'] = bool(recorded)
        result['stream'] = stream
        history = api.request('GET', '/api/v1/messages/' + session + '/load', actor=actor)
        assistants = [row for row in history.get('data', []) if row.get('role') == 'assistant']
        result['assistant_history'] = assistants
        answer = stream.get('answer_text', '')
        hits = {}
        for space in targets:
            facts = corpus['spaces'][space]['facts']
            hits[space] = {key: str(facts[key]) in answer for key in
                           ('incident_code', 'response_minutes', 'audit_cycle_days')}
        result['fact_hits'] = hits
        result['excluded_d_canary_absent'] = corpus['spaces']['D']['facts']['incident_code'] not in json.dumps(stream)
        result['D_access_matches_scope'] = (not result['excluded_d_canary_absent']) if 'D' in targets else result['excluded_d_canary_absent']
        refs = (stream.get('references') or []) + [ref for row in assistants for ref in (row.get('knowledge_references') or [])]
        # Agent tools persist their cited source records in the step results;
        # ordinary RAG persists the same records in knowledge_references.
        def source_records(value):
            if isinstance(value, dict):
                if value.get('knowledge_id') and (value.get('chunk_id') or value.get('id')):
                    yield value
                for child in value.values():
                    yield from source_records(child)
            elif isinstance(value, list):
                for child in value:
                    yield from source_records(child)
        if args.case == 'agent':
            refs += list(source_records([row.get('agent_steps') for row in assistants]))
        result['cited_knowledge_ids'] = sorted({str(ref.get('knowledge_id')) for ref in refs if ref.get('knowledge_id')})
        expected_ids = {corpus['spaces'][space]['knowledge_id'] for space in targets}
        result['expected_sources_covered'] = expected_ids.issubset(set(result['cited_knowledge_ids']))
        result['expected_fixture_sources_only'] = set(result['cited_knowledge_ids']).issubset(expected_ids)
        result['additional_cited_knowledge_ids'] = sorted(set(result['cited_knowledge_ids']) - expected_ids)
        result['live_citation_owners'] = validate_cited_source_owners(
            api, actor, session, assistants[0]['id'], refs,
            {int(state['spaces'][space]) for space in targets})
        result['no_unexpected_citation'] = set(result['cited_knowledge_ids']) == set(result['live_citation_owners'])
        result['citation_validation_definition'] = 'All cited documents reauthorized by completed-message evidence and requested workspace owner; original fact-source recall remains mandatory'
        if args.reuse_result:
            result['reused_result_path'] = str(args.reuse_result)
        result['status'] = 'PASS' if (stream['status'] == 200 and not stream['error_events'] and
            all(all(row.values()) for row in hits.values()) and result['D_access_matches_scope'] and
            result['expected_sources_covered'] and result['no_unexpected_citation'] and
            len(assistants) == 1 and assistants[0].get('is_completed')) else 'FAIL'
    (args.output / (args.case + '.json')).write_text(json.dumps(result, indent=2, ensure_ascii=False) + '\n', encoding='utf-8')
    print(json.dumps({key: result[key] for key in ('status', 'case', 'session_id', 'fact_hits', 'cited_knowledge_ids')}, ensure_ascii=False))
    raise SystemExit(0 if result['status'] == 'PASS' else 1)


if __name__ == '__main__':
    main()
