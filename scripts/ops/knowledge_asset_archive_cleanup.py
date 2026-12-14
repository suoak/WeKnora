"""Delete only old Docker-image archives below owned KnowHub test roots.

Database/queue/document backups and all MySQL paths are excluded by construction.
Only individual regular files are unlinked; directories are never removed.
"""
import argparse
import json

import knowledge_asset_host_consolidate as consolidate
import upstream_v091_test_host as host

REMOTE = r'''
import datetime,gzip,hashlib,json,os,pathlib,re,socket,subprocess,time
assert socket.gethostname()=='aqyfzx10' and os.geteuid()==1000
assert subprocess.check_output(['systemctl','is-active','mysql'],text=True).strip()=='active'
mysql_pid=subprocess.check_output(['pgrep','-x','mysqld'],text=True).strip()
names={'image.tar.gz','image.tar','app-image.tar.gz','app-image.tar',
 'frontend-image.tar.gz','frontend-image.tar','docreader-image.tar.gz','docreader-image.tar'}
skip={'data','files','data-files','data-postgres','data-redis','feishu-staging','private','certs',
 '.git','node_modules','source','gomodcache','gocache','go-cache','postgres','redis'}
def roots():
 return [p for base in [pathlib.Path('/mnt/sata0'),pathlib.Path('/home/aqyfzx')]
  for p in base.glob('knowhub*') if p.is_dir() and p.resolve()==p and p.stat().st_uid==os.geteuid()]
def docker_image_archive(p):
 try:
  with (gzip.open(p,'rb') if p.name.endswith('.gz') else p.open('rb')) as stream:
   header=stream.read(512)
  first=header[:100].split(b'\0',1)[0].decode('ascii')
  return header[257:262]==b'ustar' and (first.startswith(('blobs/','manifest.json','repositories'))
   or re.match(r'^[a-f0-9]{64}/',first) is not None)
 except (OSError,EOFError,UnicodeError): return False
def mounts():
 ids=subprocess.check_output(['docker','ps','-aq'],text=True).split()
 raw=json.loads(subprocess.check_output(['docker','inspect',*ids],text=True)) if ids else []
 return [m['Source'] for c in raw for m in c['Mounts']]
def open_files():
 result=set()
 for process in pathlib.Path('/proc').iterdir():
  if not process.name.isdigit(): continue
  try:
   if process.stat().st_uid!=os.geteuid(): continue
   for descriptor in (process/'fd').iterdir():
    try: result.add(os.readlink(str(descriptor)))
    except OSError: pass
  except OSError: pass
 return result
def safe(p,allowed,mounted,opened):
 return (p.resolve()==p and not p.is_symlink() and p.is_file() and p.stat().st_uid==os.geteuid()
  and any(os.path.commonpath([str(p),str(base)])==str(base) for base in allowed)
  and not any(word in str(p).lower() for word in ['mysql','mariadb','percona'])
  and not any(os.path.commonpath([str(p),m])==m for m in mounted) and str(p) not in opened)
allowed=roots();mounted=mounts();opened=open_files()
if ACTION=='plan':
 candidates=[]
 for base in allowed:
  for directory,dirs,files in os.walk(str(base),followlinks=False):
   relative=pathlib.Path(directory).relative_to(base)
   dirs[:]=[d for d in dirs if d not in skip and not any(w in d.lower() for w in ['mysql','mariadb','percona'])]
   if len(relative.parts)>=4: dirs[:]=[]
   for name in set(files)&names:
    p=pathlib.Path(directory)/name
    if not safe(p,allowed,mounted,opened) or not docker_image_archive(p): continue
    s=p.stat();role=name.split('-image')[0] if '-image' in name else 'bundle'
    candidates.append(dict(path=str(p),bytes=s.st_size,mtime_ns=s.st_mtime_ns,inode=s.st_ino,
                           device=s.st_dev,role=role))
 latest={}
 for item in candidates:
  if item['mtime_ns']>latest.get(item['role'],dict(mtime_ns=0))['mtime_ns']: latest[item['role']]=item
 selected=[i for i in candidates if i!=latest[i['role']] and i['mtime_ns']<(time.time()-7*86400)*10**9]
 print(json.dumps(dict(items=selected,retained=list(latest.values()),candidate_count=len(candidates))))
else:
 namespace={'__name__':'archive_cleanup_admission'}
 exec(GUARD,namespace);namespace['require_admission']('stage',0)
 root=pathlib.Path(PARENT)/'host-archive-cleanup-20261214'
 assert root.parent.resolve()==pathlib.Path(PARENT) and root.parent.stat().st_uid==os.geteuid()
 root.mkdir(mode=0o700,exist_ok=True)
 assert root.resolve()==root and not root.is_symlink() and root.stat().st_uid==os.geteuid()
 removed=[]
 for item in ITEMS:
  p=pathlib.Path(item['path'])
  receipt=root/(hashlib.sha256(str(p).encode()).hexdigest()+'.json')
  if receipt.exists():
   assert json.loads(receipt.read_text())==item and not p.exists()
   removed.append(item)
   continue
  assert p.name in names and safe(p,allowed,mounts(),open_files())
  s=p.stat()
  assert (s.st_ino,s.st_dev,s.st_size,s.st_mtime_ns)==(item['inode'],item['device'],item['bytes'],item['mtime_ns'])
  assert s.st_mtime_ns<(time.time()-7*86400)*10**9 and docker_image_archive(p)
  p.unlink()
  receipt.write_text(json.dumps(item))
  removed.append(item)
  assert subprocess.check_output(['systemctl','is-active','mysql'],text=True).strip()=='active'
  assert subprocess.check_output(['pgrep','-x','mysqld'],text=True).strip()==mysql_pid
 print(json.dumps(dict(removed=removed,removed_file_bytes=sum(i['bytes'] for i in removed),
                      mysql_active=True,mysql_pid_unchanged=True)))
'''

if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('action', choices=['plan','apply'])
    parser.add_argument('--batch', type=int)
    args = parser.parse_args()
    plan = consolidate.EVIDENCE / 'host-archive-cleanup-plan.json'
    items=[]
    if args.action=='plan':
        receipt=plan
    else:
        if args.batch is None:
            raise SystemExit('explicit batch required')
        selected=json.loads(plan.read_text(encoding='utf8'))['items']
        items=selected[args.batch*2:(args.batch+1)*2]
        if not items:
            raise SystemExit('empty batch')
        receipt=consolidate.EVIDENCE/('host-archive-cleanup-'+str(args.batch)+'.json')
    if receipt.exists():
        raise SystemExit('receipt exists; inspect before replay')
    code=('ACTION='+repr(args.action)+'\nITEMS='+repr(items)+'\nGUARD='+repr(host.resource_guard_source())
          +'\nPARENT='+repr(host.PARENT)+'\n'+REMOTE)
    with host.connect() as client:
        result=json.loads(host.execute(client,code,240))
    receipt.write_text(json.dumps(result,indent=2)+'\n',encoding='utf8')
    print(json.dumps(dict(items=len(result.get('items',result.get('removed',[]))),
        batches=(len(result.get('items',[]))+1)//2,candidate_count=result.get('candidate_count'),
        retained=len(result.get('retained',[])))))
