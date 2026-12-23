import hashlib
import json
import pathlib
import sys

root=pathlib.Path('retrieval-budget-evidence')
root.mkdir(exist_ok=True)
rows=[]
ok=True
for gate in sys.argv[1:]:
    status=root/(gate+'.exit')
    logfile=root/(gate+'.log')
    code=int(status.read_text().strip()) if status.exists() else None
    events=[]
    if logfile.exists():
        for line in logfile.read_text(encoding='utf-8',errors='replace').splitlines():
            if line.startswith('{'):
                try:
                    event=json.loads(line)
                except ValueError:
                    continue
                if 'Action' in event: events.append(event)
    output_tails={}
    for event in events:
        if 'Output' in event:
            key=(event.get('Package'),event.get('Test'))
            output_tails.setdefault(key,[]).append(event['Output'])
            output_tails[key]=output_tails[key][-8:]
    skipped=[{'package':e.get('Package'),'test':e.get('Test'),
              'output_tail':output_tails.get((e.get('Package'),e.get('Test')),[])}
             for e in events if e['Action']=='skip']
    rows.append({'gate':gate,'exit':code,
        'pass':sum(e['Action']=='pass' and bool(e.get('Test')) for e in events),
        'fail':sum(e['Action']=='fail' for e in events),
        'skipped':skipped,
        'packages':{e['Package']:e.get('Elapsed') for e in events if e['Action']=='pass' and not e.get('Test')}})
    ok=ok and code==0
(root/'summary.json').write_text(json.dumps({'all_exits_zero':ok,'gates':rows},indent=2),encoding='utf-8')
manifest={p.name:hashlib.sha256(p.read_bytes()).hexdigest() for p in root.iterdir() if p.is_file() and p.name!='sha256-manifest.json'}
(root/'sha256-manifest.json').write_text(json.dumps(manifest,indent=2),encoding='utf-8')
print(json.dumps(rows,indent=2))
raise SystemExit(0 if ok else 1)
