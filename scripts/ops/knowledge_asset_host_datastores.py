"""Gracefully retire historical test data stores while retaining files and queues."""
import argparse
import json

import knowledge_asset_host_consolidate as consolidate
import upstream_v091_test_host as host

PG = 'sha256:d6fb8f50e25ea880d20e3acad6862931f97cb23abf4efa9c6256d2e112ed8de4'
REDIS = 'sha256:426f6fb54a1b82a2254bce70e5f4a72d15c14ecd3cc70d799465b956e7a32548'
REMOTE = r'''
import datetime,hashlib,json,os,pathlib,shlex,socket,subprocess
assert socket.gethostname()=='aqyfzx10' and os.geteuid()==1000
def run(*args):
 return subprocess.check_output(list(args),text=True,timeout=65).strip()
def redis(c,*args):
 password=None
 for mount in c['Mounts']:
  if mount['Destination']=='/usr/local/etc/redis/redis.conf' and mount['Type']=='bind':
   config=pathlib.Path(mount['Source'])
   base='/mnt/sata0/knowhub-feishu-v2-builds'
   assert config.resolve()==config and os.path.commonpath([str(config),base])==base
   for line in config.read_text().splitlines():
    values=shlex.split(line,comments=True)
    if values and values[0].lower()=='requirepass':
     assert len(values)==2
     password=values[1]
 command=c['Config'].get('Cmd') or []
 if '--requirepass' in command:
  index=command.index('--requirepass')
  assert index+1<len(command)
  password=command[index+1]
 for argument in command:
  if argument.startswith('--requirepass='):
   password=argument.split('=',1)[1]
 if password is None:
  command=['docker','exec',c['Id'],'redis-cli','--raw',*args]
  data=None
 else:
  assert '\n' not in password and '\x00' not in password
  # The secret travels only on stdin into the container-local environment;
  # it is absent from host argv, Docker metadata, receipts and logs.
  script='IFS= read -r REDISCLI_AUTH; export REDISCLI_AUTH; exec redis-cli --raw "$@"'
  command=['docker','exec','-i',c['Id'],'sh','-c',script,'asset-redis',*args]
  data=password+'\n'
 return subprocess.run(command,input=data,text=True,stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=65)
assert run('systemctl','is-active','mysql')=='active'
mysql_pid=run('pgrep','-x','mysqld')
namespace={'__name__':'consolidation_admission'}
exec(GUARD,namespace)
namespace['require_admission']('stage',1024**3)
root=pathlib.Path(PARENT)/'host-consolidation-20261214'
assert root.parent.resolve()==pathlib.Path(PARENT) and root.parent.stat().st_uid==os.geteuid()
root.mkdir(mode=0o700,exist_ok=True)
assert not root.is_symlink() and root.stat().st_uid==os.geteuid()
results=[]
for item in ITEMS:
 assert item['name'].startswith(('knowhub-','wiki-explicit-')) and item['name'] not in KEEP
 c=json.loads(run('docker','inspect',item['id']))[0]
 assert c['Name'].lstrip('/')==item['name'] and c['Image']==item['image_id']
 assert c['Image'] in (PG,REDIS)
 assert not any(x in c['Config']['Image'].lower() for x in ['mysql','mariadb','percona'])
 directory=root/item['id']
 assert not directory.is_symlink() and directory.resolve()==directory
 if (directory/'result.json').exists():
  previous=json.loads((directory/'result.json').read_text())
  assert previous['id']==item['id'] and c['State']['Status']=='exited'
  results.append(previous)
  continue
 recovering_redis=(c['Image']==REDIS and c['State']['Status']=='exited'
  and c['State']['ExitCode']==0 and not c['State']['OOMKilled'])
 assert c['State']['Status']=='running' or recovering_redis
 if directory.exists():
  assert set(p.name for p in directory.iterdir())=={'intent.json'}, 'inspect partial snapshot before retry'
  assert json.loads((directory/'intent.json').read_text())['id']==item['id']
 else:
  assert not recovering_redis, 'missing original shutdown intent'
  directory.mkdir(mode=0o700)
 result=dict(id=item['id'],name=item['name'],previous_restart=item['restart'])
 if not (directory/'intent.json').exists():
  (directory/'intent.json').write_text(json.dumps(result))
 if c['Image']==REDIS:
  assert any(m['Destination']=='/data' and m['RW'] for m in c['Mounts']), 'Redis persistent mount missing'
  if not recovering_redis:
   response=redis(c,'CONFIG','GET','dir','dbfilename')
   assert response.returncode==0
   config=response.stdout.strip().splitlines()
   assert len(config)==4, 'unverified Redis config'
   config=dict(zip(config[::2],config[1::2]))
   assert config=={'dir':'/data','dbfilename':'dump.rdb'}, 'unexpected Redis persistence path'
   run('docker','update','--restart=no',item['id'])
   # Docker may kill redis-cli after the server finishes a clean shutdown.
   # Accept that exec result only with server exit=0, no OOM and a fresh RDB.
   shutdown=redis(c,'SHUTDOWN','SAVE')
   assert shutdown.returncode in (0,137), 'Redis shutdown failed; inspect before retry'
   result['shutdown_exec_code']=shutdown.returncode
  assert run('docker','wait',item['id'])=='0', 'Redis server did not exit cleanly'
  after=json.loads(run('docker','inspect',item['id']))[0]
  assert after['State']['Status']=='exited' and after['State']['ExitCode']==0 and not after['State']['OOMKilled']
  snapshot=directory/'dump.rdb'
  run('docker','cp',item['id']+':/data/dump.rdb',str(snapshot))
  assert snapshot.is_file() and not snapshot.is_symlink() and snapshot.stat().st_size>0
  assert snapshot.stat().st_mtime >= (directory/'intent.json').stat().st_mtime-2, 'stale Redis snapshot'
  os.chmod(snapshot,0o600)
  digest=hashlib.sha256()
  with snapshot.open('rb') as stream:
   assert stream.read(5)==b'REDIS', 'invalid Redis snapshot header'
   stream.seek(0)
   for chunk in iter(lambda:stream.read(1024*1024),b''): digest.update(chunk)
  result.update(snapshot_bytes=snapshot.stat().st_size,snapshot_sha256=digest.hexdigest())
 else:
  # Historical fixtures may use container-local or tmpfs PGDATA. Export
  # every database read-only before shutdown; do not assume a durable mount.
  environment=dict(e.split('=',1) for e in c['Config'].get('Env',[]) if '=' in e)
  username=environment.get('POSTGRES_USER','postgres')
  snapshot=directory/'cluster.sql'
  descriptor=os.open(str(snapshot),os.O_WRONLY|os.O_CREAT|os.O_EXCL,0o600)
  with os.fdopen(descriptor,'wb') as stream:
   completed=subprocess.run(['docker','exec','-u','postgres',item['id'],'pg_dumpall',
                            '--username',username,'--no-role-passwords'],stdout=stream,
                            stderr=subprocess.PIPE,timeout=65)
  assert completed.returncode==0, 'historical test DB backup failed; database left running'
  assert snapshot.stat().st_size>0
  digest=hashlib.sha256()
  with snapshot.open('rb') as stream:
   for chunk in iter(lambda:stream.read(1024*1024),b''): digest.update(chunk)
  result.update(snapshot_bytes=snapshot.stat().st_size,snapshot_sha256=digest.hexdigest())
  run('docker','update','--restart=no',item['id'])
  run('docker','stop','--time','45',item['id'])
  after=json.loads(run('docker','inspect',item['id']))[0]
  assert after['State']['Status']=='exited' and after['State']['ExitCode']==0
 result.update(status='stopped',mysql_active=run('systemctl','is-active','mysql')=='active',
               mysql_pid_unchanged=run('pgrep','-x','mysqld')==mysql_pid)
 assert result['mysql_active'] and result['mysql_pid_unchanged']
 (directory/'result.json').write_text(json.dumps(result))
 results.append(result)
print(json.dumps(dict(results=results)))
'''

if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--batch', type=int, required=True)
    args = parser.parse_args()
    inventory = json.loads((consolidate.EVIDENCE / 'host-consolidation-inventory.json').read_text(encoding='utf8'))
    items = [c for c in inventory['containers'] if c['state']=='running' and c['name'] not in consolidate.KEEP
             and c['name'].startswith(('knowhub-', 'wiki-explicit-')) and c['image_id'] in (PG, REDIS)]
    items.sort(key=lambda c: (c['image_id'] != PG, c['name']))
    batch = items[args.batch * 3:(args.batch + 1) * 3]
    if not batch:
        raise SystemExit('empty batch')
    receipt = consolidate.EVIDENCE / ('host-stop-datastores-'+str(args.batch)+'.json')
    if receipt.exists():
        raise SystemExit('batch already recorded')
    code = ('ITEMS='+repr(batch)+'\nKEEP='+repr(consolidate.KEEP)+'\nPG='+repr(PG)+'\nREDIS='+repr(REDIS)
            +'\nPARENT='+repr(host.PARENT)+'\nGUARD='+repr(host.resource_guard_source())+'\n'+REMOTE)
    with host.connect() as client:
        result = json.loads(host.execute(client, code, 240))
    receipt.write_text(json.dumps(result,indent=2)+'\n',encoding='utf8')
    print(json.dumps(dict(batches=(len(items)+2)//3,**result)))
