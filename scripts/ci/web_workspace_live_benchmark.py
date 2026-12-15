"""Measure controlled real evidence recall and paired single/cross scope latency.

Twenty fixed synthetic questions, at most two active HTTP conversations. No
membership, model, corpus or deployment mutations. This is a small test corpus.
"""
import argparse
from concurrent.futures import ThreadPoolExecutor, as_completed
import json
from pathlib import Path
import re
import statistics

from cross_workspace_live_common import LiveHTTPClient
from office_test_remote import connect
from web_workspace_http_fixtures import FixtureActor, open_verified_fixture_api
from web_workspace_live_answers import validate_cited_source_owners


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--manifest', type=Path, required=True)
    parser.add_argument('--corpus', type=Path, required=True)
    parser.add_argument('--models', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    manifest = json.loads(args.manifest.read_text(encoding='utf-8'))
    corpus = json.loads(args.corpus.read_text(encoding='utf-8'))
    models = json.loads(args.models.read_text(encoding='utf-8'))
    assert corpus['status'] == models['status'] == 'PASS'
    assert corpus['source_sha'] == models['source_sha'] == manifest['source_sha']
    fields = {'incident_code': 'incident response code', 'response_minutes': 'response deadline in minutes',
              'audit_cycle_days': 'audit cycle in days'}
    questions = []
    def add(spaces, wanted, mode='all_accessible_workspaces', pair=None):
        names = ', '.join(corpus['spaces'][space]['facts']['project'] for space in spaces)
        query = 'Using the policy sources, give the ' + ', '.join(fields[field] for field in wanted)
        query += ' for ' + names + '. Answer briefly with the exact values and cite the source for each project.'
        questions.append(dict(id=len(questions) + 1, spaces=list(spaces), fields=list(wanted),
                              mode=mode, query=query, pair=pair))
    for space in 'ABC':
        for field in fields:
            add(space, [field])
    for pair in ('AB', 'AC', 'BC'):
        add(pair, fields)
    add('ABC', fields)
    for field in fields:
        add('A', [field], 'current_workspace', field)
        add('A', [field], 'all_accessible_workspaces', field)
    add('ABC', ['incident_code'])
    assert len(questions) == 20
    args.output.mkdir(parents=True, exist_ok=True)
    receipt = dict(status='IN_PROGRESS', source_sha=manifest['source_sha'], bounded_concurrency=2,
                   questions=questions, results=[], corpus_documents=4, corpus_authorized_documents=3,
                   scope='controlled small corpus; not a production scale performance claim')
    def save():
        (args.output / 'result.json').write_text(json.dumps(receipt, indent=2, ensure_ascii=False) + '\n', encoding='utf-8')
    save()
    with open_verified_fixture_api(manifest) as api:
        with connect() as remote:
            with remote.open_sftp() as sftp, sftp.file(manifest['remote_dir'] + '/root-fixture-private.json') as handle:
                state = json.loads(handle.read())
        original = FixtureActor(**state['actors']['subject'])
        actor = api.login(original.email, original.password)
        def run(question):
            result = dict(id=question['id'], status='FAIL', mode=question['mode'], pair=question['pair'])
            try:
                session = api.request('POST', '/api/v1/sessions', {'title': 'Controlled benchmark ' + str(question['id'])}, actor)['data']['id']
                result['session_id'] = session
                client = LiveHTTPClient(api.origin, [actor.token, actor.password])
                stream = client.stream_sse('POST', '/api/v1/knowledge-chat/' + session, token=actor.token,
                    headers={'X-Tenant-ID': str(actor.tenant_id)}, timeout=120, body={
                        'query': question['query'], 'summary_model_id': models['workspaces']['A']['model_ids_by_role']['chat'],
                        'agent_id': 'builtin-quick-answer', 'disable_title': True,
                        'knowledge_scope': {'mode': question['mode']},
                    })
                result['stream'] = stream
                refs = stream.get('references') or []
                found = {ref.get('knowledge_id') for ref in refs}
                expected = {corpus['spaces'][space]['knowledge_id'] for space in question['spaces']}
                result['expected_sources'] = sorted(expected)
                result['recalled_sources'] = sorted(found & expected)
                history = api.request('GET', '/api/v1/messages/' + session + '/load', actor=actor)['data']
                assistants = [row for row in history if row.get('role') == 'assistant' and row.get('is_completed')]
                assert len(assistants) == 1
                tenant_ids = {int(state['spaces'][space]) for space in ('A' if question['mode'] == 'current_workspace' else 'ABC')}
                owners = validate_cited_source_owners(api, actor, session, assistants[0]['id'], refs, tenant_ids)
                result['live_citation_owners'] = owners
                result['citations_authorized_and_located'] = bool(refs) and all(
                    ref.get('knowledge_id') in owners and
                    ref.get('knowledge_base_id') == owners[ref['knowledge_id']]['knowledge_base_id'] and
                    str((ref.get('metadata') or {}).get('tenant_id')) == str(owners[ref['knowledge_id']]['tenant_id'])
                    for ref in refs)
                result['fact_hits'] = {space: {field: bool(re.search(
                    r'(?<![A-Za-z0-9])' + re.escape(str(corpus['spaces'][space]['facts'][field])) +
                    r'(?![A-Za-z0-9])', stream.get('answer_text', ''))) for field in question['fields']}
                    for space in question['spaces']}
                result['D_canary_absent'] = corpus['spaces']['D']['facts']['incident_code'] not in json.dumps(stream)
                result['status'] = 'PASS' if (stream['status'] == 200 and not stream['error_events'] and
                    expected.issubset(found) and result['citations_authorized_and_located'] and
                    all(all(hits.values()) for hits in result['fact_hits'].values()) and result['D_canary_absent']) else 'FAIL'
            except Exception as error:
                result['failure'] = str(error) or type(error).__name__
            return result
        with ThreadPoolExecutor(max_workers=2) as workers:
            futures = [workers.submit(run, question) for question in questions]
            for future in as_completed(futures):
                result = future.result()
                receipt['results'].append(result)
                save()
                print(json.dumps({'question': result['id'], 'status': result['status'],
                                  'total_ms': result.get('stream', {}).get('total_ms')}), flush=True)
    rows = receipt['results']
    expected_count = sum(len(row.get('expected_sources', [])) for row in rows)
    recalled_count = sum(len(row.get('recalled_sources', [])) for row in rows)
    receipt['evidence_recall_rate'] = recalled_count / expected_count if expected_count else 0
    receipt['passed_questions'] = sum(row['status'] == 'PASS' for row in rows)
    receipt['citation_validation_rate'] = sum(bool(row.get('citations_authorized_and_located')) for row in rows) / 20
    receipt['evidence_recall_definition'] = 'document-level recall against controlled expected source IDs'
    receipt['latency_definition'] = 'end-to-end HTTP conversation duration including model generation, not retrieval-only time'
    receipt['paired_end_to_end_latency_ms'] = {
        mode: {metric: statistics.median([row['stream'][metric] for row in rows if row.get('pair') and
                                          row['mode'] == mode and 'stream' in row])
               for metric in ('ttfb_ms', 'total_ms')}
        for mode in ('current_workspace', 'all_accessible_workspaces')}
    for mode, timings in receipt['paired_end_to_end_latency_ms'].items():
        samples = [row['stream']['total_ms'] for row in rows if row.get('pair') and row['mode'] == mode]
        timings.update(max_total_ms=max(samples), paired_samples=len(samples))
    receipt['status'] = 'PASS' if receipt['passed_questions'] == 20 and receipt['evidence_recall_rate'] >= .95 else 'FAIL'
    save()
    print(json.dumps({key: receipt[key] for key in ('status', 'passed_questions', 'evidence_recall_rate', 'citation_validation_rate')}))
    raise SystemExit(0 if receipt['status'] == 'PASS' else 1)


if __name__ == '__main__':
    main()
