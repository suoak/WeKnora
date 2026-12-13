"""Read-only test routing/capacity inventory; no secrets or process mutations."""
import importlib.util
import json
from pathlib import Path

ROOT = Path(__file__).resolve().parents[3]
spec = importlib.util.spec_from_file_location("test_host", ROOT / "scripts/ops/upstream_v091_test_host.py")
host = importlib.util.module_from_spec(spec)
spec.loader.exec_module(host)
REMOTE = r'''
import datetime,json,os,socket,subprocess
assert socket.gethostname()=='aqyfzx10' and os.geteuid()==1000
def run(argv):
 p=subprocess.run(argv,capture_output=True,text=True,check=True,timeout=15)
 return p.stdout
out={'mode':'READ_ONLY','observed_utc':datetime.datetime.now(datetime.timezone.utc).isoformat(),'services':[]}
for name in ['knowhub-feishu-single-app-20261211','knowhub-feishu-v2-d6e99d894d3a-frontend-1',
 'knowhub-feishu-v2-d6e99d894d3a-postgres-1','knowhub-ingestion-d72f173c5-app',
 'knowhub-ingestion-d72f173c5-frontend','knowhub-ingestion-d72f173c5-postgres']:
 c=json.loads(run(['docker','inspect',name]))[0]
 out['services'].append({'name':name,'running':c['State']['Running'],
  'health':c['State'].get('Health',{}).get('Status'),
  'ports':c['NetworkSettings']['Ports'],
  'networks':list(c['NetworkSettings']['Networks']),
  'image':c['Image']})
print(json.dumps(out))
'''

if __name__ == "__main__":
    with host.connect() as client:
        result = json.loads(host.execute(client, REMOTE, 45))
        guard_source = host.resource_guard_source()
        snapshot = json.loads(host.execute(client, "import json\nn={\"__name__\":\"resource_snapshot\"}\n"
                                          + f"exec({guard_source!r},n)\n"
                                          + "s=n['read_snapshot']()\n"
                                          + "print(json.dumps({'snapshot':s,'stage_reasons':"
                                          + "n['admission_reasons'](s,'stage')}))", 30))
        result["resource_admission"] = snapshot
    destination = Path(__file__).parent / "evidence/test-target.json"
    destination.write_text(json.dumps(result, indent=2) + "\n", encoding="utf8")
    print(json.dumps(result))
