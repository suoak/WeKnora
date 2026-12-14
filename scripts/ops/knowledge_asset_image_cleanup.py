"""Remove only unreferenced, explicitly planned KnowHub image tags; never force/prune."""
import argparse
import json

import knowledge_asset_host_consolidate as consolidate
import upstream_v091_test_host as host

REMOTE = r'''
import datetime,hashlib,json,os,pathlib,socket,subprocess
assert socket.gethostname()=='aqyfzx10' and os.geteuid()==1000
def docker(*args):
 return subprocess.check_output(['docker',*args],text=True,timeout=60).strip()
def referenced():
 ids=docker('ps','-aq').split()
 return {c['Image'] for c in json.loads(docker('inspect',*ids))} if ids else set()
mysql_pid=subprocess.check_output(['pgrep','-x','mysqld'],text=True).strip()
assert subprocess.check_output(['systemctl','is-active','mysql'],text=True).strip()=='active'
before=os.statvfs('/mnt/sata0')
if ACTION=='plan':
 refs=referenced()
 images=[json.loads(l) for l in docker('image','ls','--no-trunc','--format','{{json .}}').splitlines()]
 selected=[dict(reference=i['Repository']+':'+i['Tag'],image_id=i['ID']) for i in images
  if i['Repository'].startswith(('knowhub-','weknora-custom/','weknora-local/','weknora-mcp'))
  and i['Tag']!='<none>' and i['ID'] not in refs]
 print(json.dumps(dict(observed_utc=datetime.datetime.now(datetime.timezone.utc).isoformat(),items=selected)))
else:
 namespace={'__name__':'image_cleanup_admission'}
 exec(GUARD,namespace)
 namespace['require_admission']('stage',0)
 root=pathlib.Path(PARENT)/'host-image-cleanup-20261214'
 assert root.parent.resolve()==pathlib.Path(PARENT) and root.parent.stat().st_uid==os.geteuid()
 root.mkdir(mode=0o700,exist_ok=True)
 assert root.resolve()==root and not root.is_symlink() and root.stat().st_uid==os.geteuid()
 results=[]
 for item in ITEMS:
  assert item['reference'].startswith(('knowhub-','weknora-custom/','weknora-local/','weknora-mcp'))
  receipt=root/(hashlib.sha256(item['reference'].encode()).hexdigest()+'.json')
  if receipt.exists():
   previous=json.loads(receipt.read_text())
   assert previous['reference']==item['reference'] and previous['image_id']==item['image_id']
   results.append(previous)
   continue
  current=json.loads(docker('image','inspect',item['reference']))[0]
  assert current['Id']==item['image_id'] and current['Id'] not in referenced()
  # No --force: a new container reference fails closed at the Docker daemon.
  removal=subprocess.run(['docker','image','rm',item['reference']],capture_output=True,text=True,timeout=60)
  result=dict(item,status='removed' if removal.returncode==0 else 'retained_dependency')
  receipt.write_text(json.dumps(result))
  results.append(result)
  assert subprocess.check_output(['systemctl','is-active','mysql'],text=True).strip()=='active'
  assert subprocess.check_output(['pgrep','-x','mysqld'],text=True).strip()==mysql_pid
 after=os.statvfs('/mnt/sata0')
 print(json.dumps(dict(removed=results,mysql_active=True,mysql_pid_unchanged=True,
  disk_available_before=before.f_bavail*before.f_frsize,disk_available_after=after.f_bavail*after.f_frsize)))
'''

if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('action', choices=['plan', 'apply'])
    parser.add_argument('--batch', type=int)
    args = parser.parse_args()
    plan = consolidate.EVIDENCE / 'host-image-cleanup-plan.json'
    batch = []
    if args.action == 'apply':
        if args.batch is None:
            raise SystemExit('explicit batch required')
        selected = json.loads(plan.read_text(encoding='utf8'))['items']
        batch = selected[args.batch*8:(args.batch+1)*8]
        if not batch:
            raise SystemExit('empty batch')
        receipt = consolidate.EVIDENCE / ('host-image-cleanup-'+str(args.batch)+'.json')
        if receipt.exists():
            raise SystemExit('batch already recorded; inspect before replay')
    else:
        if plan.exists():
            raise SystemExit('plan already exists; keep original evidence')
        receipt = plan
    code = ('ACTION='+repr(args.action)+'\nITEMS='+repr(batch)+'\nGUARD='+repr(host.resource_guard_source())
            +'\nPARENT='+repr(host.PARENT)+'\n'+REMOTE)
    with host.connect() as client:
        result = json.loads(host.execute(client, code, 240))
    receipt.write_text(json.dumps(result,indent=2)+'\n',encoding='utf8')
    print(json.dumps(dict(items=len(result.get('items',result.get('removed',[]))),
                         batches=(len(result.get('items',[]))+7)//8,
                         mysql_active=result.get('mysql_active'))))
