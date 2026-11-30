"""Strict actual test event inventory. Pure verifier; never runs tests itself."""
import json
from pathlib import Path
import sys

def verify(events,manifest):
 if len(manifest['roots']) != 4 or sum(map(len,manifest['roots'].values())) != 19 or len(manifest['roots'].get('TestGrepDiagnosticActualSearchPattern',[])) != 6: raise ValueError('frozen mandatory inventory size changed')
 if manifest.get('expected_package') != 'github.com/Tencent/WeKnora/internal/application/service': raise ValueError('unexpected mandatory package')
 expected=set(manifest['roots'])
 for root,subcases in manifest['roots'].items():
  expected.update(root+'/'+name for name in subcases)
 actions={name:[] for name in expected};package_pass=0
 for line in events.splitlines():
  event=json.loads(line);action=event.get('Action');name=event.get('Test')
  if action in {'fail','skip','build-fail'}:raise ValueError('actual fail/skip event')
  if event.get('Package') != manifest['expected_package']: raise ValueError('foreign or missing actual package')
  if name is not None:
   if name not in expected:raise ValueError('unexpected actual test name')
   if action in {'run','pass'}:actions[name].append(action)
  elif action=='pass':package_pass+=1
 if package_pass!=1:raise ValueError('missing/duplicate package PASS')
 if any(value!=['run','pass'] for value in actions.values()):raise ValueError('missing/duplicate actual run+PASS')
 return {'status':'ACTUAL_PASS','roots':len(manifest['roots']),'subcases':len(expected)-len(manifest['roots']),'skip':0}
if __name__=='__main__':
 if len(sys.argv)!=3:raise SystemExit('usage: verify_events.py test.jsonl expected.json')
 print(json.dumps(verify(Path(sys.argv[1]).read_text(),json.loads(Path(sys.argv[2]).read_text())),sort_keys=True))
