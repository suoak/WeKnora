"""Consolidate explicitly inventoried KnowHub test workloads; protect other services.

This script stops old workers but never removes containers, volumes or queues.
Database shutdown and image/archive cleanup are separate reviewed operations.
"""
import argparse
import json
from pathlib import Path

import upstream_v091_test_host as host

EVIDENCE = host.ROOT / 'docs/development/knowledge-asset-protection/evidence/local'
KEEP = {
    'knowhub-feishu-single-app-20261211', 'knowhub-feishu-single-redis-20261211',
    'knowhub-feishu-v2-d6e99d894d3a-frontend-1',
    'knowhub-feishu-v2-d6e99d894d3a-postgres-1',
    'knowhub-feishu-v2-d6e99d894d3a-docreader-1',
    'knowhub-feishu-v2-d6e99d894d3a-entry-1',
    'knowhub-feishu-v2-d6e99d894d3a-entry-preview-1',
    'knowhub-feishu-tls8443-20261211',
}
EXTRA = {'knowhub-feishu-clean-frontend-20261211'}
REMOTE = r'''
import datetime,json,os,pathlib,socket,subprocess
assert socket.gethostname()=='aqyfzx10' and os.geteuid()==1000
def run(*args):
 return subprocess.check_output(list(args),text=True,timeout=65).strip()
assert run('systemctl','is-active','mysql')=='active'
mysql_before=run('pgrep','-x','mysqld').splitlines()
result=[]
for item in ITEMS:
 assert item['name'].startswith(('knowhub-','wiki-explicit-')) and item['name'] not in KEEP
 c=json.loads(run('docker','inspect',item['id']))[0]
 assert c['Name'].lstrip('/')==item['name'] and c['Image']==item['image_id']
 assert not any(x in c['Config']['Image'].lower() for x in ['mysql','mariadb','percona'])
 assert c['State']['Status']=='running'
 assert item['name'].endswith(('-app','-frontend','-docreader')) or item['name'] in EXTRA
 run('docker','update','--restart=no',item['id'])
 run('docker','stop','--time','45',item['id'])
 result.append(dict(name=item['name'],id=item['id'],previous_restart=item['restart'],status='stopped'))
 assert run('systemctl','is-active','mysql')=='active'
 assert run('pgrep','-x','mysqld').splitlines()==mysql_before
print(json.dumps(dict(observed_utc=datetime.datetime.now(datetime.timezone.utc).isoformat(),
 stopped=result,mysql_active=True,mysql_pid_unchanged=True)))
'''

if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--batch', type=int)
    parser.add_argument('--extra', action='store_true')
    args = parser.parse_args()
    if args.extra == (args.batch is not None):
        raise SystemExit('select one explicit batch or the extra historical frontend')
    inventory = json.loads((EVIDENCE / 'host-consolidation-inventory.json').read_text(encoding='utf8'))
    items = [c for c in inventory['containers'] if c['state']=='running' and c['name'] not in KEEP
             and c['name'].startswith(('knowhub-', 'wiki-explicit-'))
             and c['name'].endswith(('-app', '-frontend', '-docreader'))]
    items.sort(key=lambda c: (not c['name'].endswith('-app'), c['name']))
    batch = ([c for c in inventory['containers'] if c['name'] in EXTRA] if args.extra
             else items[args.batch * 4:(args.batch + 1) * 4])
    if not batch:
        raise SystemExit('empty batch')
    receipt = EVIDENCE / ('host-stop-workloads-' + ('extra' if args.extra else str(args.batch)) + '.json')
    if receipt.exists():
        raise SystemExit('batch already recorded; inspect before replay')
    with host.connect() as client:
        code = 'ITEMS='+repr(batch)+'\nKEEP='+repr(KEEP)+'\nEXTRA='+repr(EXTRA)+'\n'+REMOTE
        result = json.loads(host.execute(client, code, 240))
    receipt.write_text(json.dumps(result, indent=2)+'\n', encoding='utf8')
    print(json.dumps(dict(batches=(len(items)+3)//4, **result)))
