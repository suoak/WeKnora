"""Read-only test-host deployment/schema inventory. Never prints container env."""
import datetime
import importlib.util
import json
from pathlib import Path
import shlex

ROOT = Path(__file__).resolve().parents[3]
REMOTE = r'''
import datetime,json,socket,subprocess
def run(args):
 p=subprocess.run(args,capture_output=True,text=True,timeout=25)
 if p.returncode: return {'exit_code':p.returncode}
 return p.stdout.strip()
out={'observed_utc':datetime.datetime.now(datetime.timezone.utc).isoformat(),'host':socket.gethostname(),'mode':'READ_ONLY','containers':[]}
ids=run(['docker','ps','-q'])
if isinstance(ids,str):
 for cid in ids.splitlines():
  raw=run(['docker','inspect',cid])
  if not isinstance(raw,str): continue
  c=json.loads(raw)[0]; labels=c['Config'].get('Labels') or {}
  item={'id':cid,'name':c['Name'],'image':c['Image'],'health':c['State'].get('Health',{}).get('Status'),
        'project':labels.get('com.docker.compose.project'),'service':labels.get('com.docker.compose.service')}
  image=run(['docker','image','inspect',c['Image'],'--format','{{json .Config.Labels}}'])
  if isinstance(image,str):
   il=json.loads(image) or {}; item['revision']=il.get('org.opencontainers.image.revision')
  if item['service'] in ('postgres','postgresql','db'):
   query="BEGIN READ ONLY; SET LOCAL statement_timeout='5s'; SELECT version,dirty FROM schema_migrations; SELECT count(*) AS soft_deleted_knowledge FROM knowledges WHERE deleted_at IS NOT NULL; ROLLBACK;"
   item['schema_and_deleted_count']=run(['docker','exec',cid,'sh','-c','exec psql -X -U "$POSTGRES_USER" -d "$POSTGRES_DB" -At -c '+__import__('shlex').quote(query)])
  out['containers'].append(item)
out['local_go']=run(['sh','-c','command -v go || true'])
out['capacity']=run(['df','-h','/','/mnt/sata0'])
print(json.dumps(out))
'''

if __name__ == '__main__':
    spec = importlib.util.spec_from_file_location('test_host', ROOT / 'docs/integration/knowhub-mcp-portal/tools/v1_host.py')
    helper = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(helper)
    try:
        with helper.connect() as client:
            _, stdout, _ = client.exec_command('python3 -c ' + shlex.quote(REMOTE), timeout=60)
            body = stdout.read(1024 * 1024)
            code = stdout.channel.recv_exit_status()
        if code:
            raise RuntimeError('remote inventory failed')
        result = json.loads(body)
    except Exception as exc:
        result = {'mode': 'READ_ONLY', 'status': 'BLOCKED', 'error_type': type(exc).__name__}
    result['recorded_utc'] = datetime.datetime.now(datetime.timezone.utc).isoformat()
    dest = Path(__file__).parent / 'evidence/test-host-inventory.json'
    dest.parent.mkdir(exist_ok=True, parents=True)
    dest.write_text(json.dumps(result, indent=2) + '\n', encoding='utf-8')
    print(json.dumps(result))
