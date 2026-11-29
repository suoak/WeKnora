"""Verify execution, not just command success. No business content is parsed."""
import json
import sys

with open(sys.argv[1], encoding='utf-8') as source:
    events = [json.loads(line) for line in source if line.strip()]
roots = {'TestPersonalTransportMatrixTwoConcurrentFirstCalls',
         'TestPersonalTransportMatrixCancellationKeyCollision'}
outcomes = {e['Test']: e['Action'] for e in events
            if e.get('Test') in roots and e['Action'] in {'pass', 'fail', 'skip'}}
assert set(outcomes) == roots and set(outcomes.values()) == {'pass'}
matrix = [e for e in events if e.get('Action') == 'pass'
          and e.get('Test', '').startswith('TestPersonalTransportMatrixTwoConcurrentFirstCalls/')]
cancel = [e for e in events if e.get('Action') == 'pass'
          and e.get('Test', '').startswith('TestPersonalTransportMatrixCancellationKeyCollision/')]
assert len(matrix) == 24 and len(cancel) == 2
assert any(e.get('Action') == 'pass' and 'Test' not in e for e in events)
assert any('PROBE_BODY_TOTAL' in e.get('Output', '') for e in events)
print(json.dumps({'matrix_cases_passed': len(matrix), 'cancel_cases_passed': len(cancel),
                  'cancel_collision_synthetic_only': True, 'production_timeout_cause_proven': False}))
