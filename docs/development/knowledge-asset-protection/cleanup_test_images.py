"""Apply the reviewed exact image list; no containers/volumes/caches are removed."""
import importlib.util
import json
from pathlib import Path

ROOT = Path(__file__).resolve().parents[3]
HERE = Path(__file__).parent

def main():
    plan = json.loads((HERE / 'evidence/cleanup-image-plan.json').read_text(encoding='utf8'))
    spec = importlib.util.spec_from_file_location('host', ROOT / 'scripts/ops/upstream_v091_test_host.py')
    host = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(host)
    remote = r'''
import datetime,json,os,socket,subprocess
assert socket.gethostname()=='aqyfzx10' and os.geteuid()==1000
def run(args,timeout=20):
 p=subprocess.run(args,capture_output=True,text=True,timeout=timeout)
 return p.returncode,p.stdout,p.stderr
out={'utc':datetime.datetime.now(datetime.timezone.utc).isoformat(),'removed':[],'skipped':[]}
out['disk_before']=run(['df','-B1','/','/mnt/sata0'])[1]
for item in reviewed:
 tag=item['Repository']+':'+item['Tag']; expected=item['ID']
 assert item['Repository'].startswith('knowhub-') and item['CreatedAt'][:10]<'2026-11-29'
 code,body,_=run(['docker','image','inspect',tag,'--format','{{.Id}}'])
 if code or body.strip()!=expected:
  out['skipped'].append({'tag':tag,'reason':'identity changed or absent'});continue
 code,body,_=run(['docker','ps','-aq','--filter','ancestor='+expected])
 if code or body.strip():
  out['skipped'].append({'tag':tag,'reason':'container reference or unknown'});continue
 try:code,body,error=run(['docker','image','rm',tag],timeout=30)
 except subprocess.TimeoutExpired:
  out['skipped'].append({'tag':tag,'reason':'TIMEOUT_UNKNOWN_DO_NOT_RETRY'});break
 if code:
  out['skipped'].append({'tag':tag,'reason':'Docker refused removal'});continue
 out['removed'].append({'tag':tag,'id':expected,'result':body.strip()})
out['disk_after']=run(['df','-B1','/','/mnt/sata0'])[1]
print(json.dumps(out))
'''
    with host.connect() as client:
        for number, offset in enumerate(range(0, len(plan['images']), 4)):
            candidates = plan['images'][offset:offset + 4]
            source = 'reviewed=' + repr(candidates) + '\n' + remote
            result = json.loads(host.execute(client, source, 150))
            dest = HERE / f'evidence/cleanup-image-batch-{number:02d}.json'
            dest.write_text(json.dumps(result, indent=2) + '\n', encoding='utf8')
            print(json.dumps({'batch': number, 'removed': len(result['removed']), 'skipped': result['skipped'], 'disk': result['disk_after']}), flush=True)
            if any('TIMEOUT' in row['reason'] for row in result['skipped']):
                break

if __name__ == '__main__':
    main()
