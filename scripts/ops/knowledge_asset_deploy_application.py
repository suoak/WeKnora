"""Replace the single KnowHub test application after source-pinned image staging.

Retains old containers, data and queues. Stops old Workers before the new APP
can migrate or write. Never falls back to an old destructive binary after
protected assets may exist. Does not operate on MySQL or production hosts.
"""
import argparse
import json
import subprocess

import upstream_v091_test_host as host


WORKER = r'''
import datetime,hashlib,http.client,json,os,pathlib,socket,subprocess,time,urllib.parse,urllib.request
assert socket.gethostname()=='aqyfzx10' and os.geteuid()==1000
root=pathlib.Path(ROOT)
assert root.resolve()==root and root.stat().st_uid==os.geteuid()
result={'source_sha':SHA,'status':'RUNNING','scope':'unified test deployment; not business E2E acceptance',
 'started_utc':datetime.datetime.now(datetime.timezone.utc).isoformat(),'components':{},'stopped_legacy_workers':[]}
prior=None
if RESUME:
 prior=json.loads((root/'deployment.json').read_text())
 assert prior['source_sha']==SHA and prior['status']=='FAIL' and not prior['components']
 assert len(prior['stopped_legacy_workers'])==3 and prior.get('database_backup_sha256')
 result.update({key:prior[key] for key in ['stopped_legacy_workers','database_backup_sha256','legacy_redis','new_redis_db']})
def save():
 p=root/'deployment.next.json';p.write_text(json.dumps(result,indent=2));p.replace(root/'deployment.json')
def run(args,timeout=60,input=None,output=None):
 p=subprocess.run(args,input=input,stdout=output or subprocess.PIPE,stderr=subprocess.PIPE,timeout=timeout)
 if p.returncode:raise RuntimeError('test deployment command failed: '+args[0])
 return p.stdout
def inspect(name):return json.loads(run(['docker','inspect',name]))[0]
class Engine(http.client.HTTPConnection):
 def __init__(self):super().__init__('localhost',timeout=90)
 def connect(self):
  self.sock=socket.socket(socket.AF_UNIX,socket.SOCK_STREAM);self.sock.connect('/var/run/docker.sock')
def api(method,path,body=None):
 c=Engine()
 try:
  data=json.dumps(body).encode() if body is not None else None
  c.request(method,'/v1.41'+path,data,{'Content-Type':'application/json'})
  response=c.getresponse();content=response.read()
  if response.status>=300:raise RuntimeError('Docker API operation rejected: '+method+' '+str(response.status))
  return json.loads(content) if content else None
 finally:c.close()
save()
try:
 ns={'__name__':'deploy_admission'};exec(GUARD,ns)
 lease=ns['acquire_execution_lease'](PARENT)
 result['admission']=ns['require_admission']('start',8*1024**3,10*1024**3)
 stage=json.loads((root/'result.json').read_text())
 assert stage['source_sha']==SHA and stage['status']=='PASS' and stage.get('finished_utc')
 assert set(stage['images'])=={'app','frontend','docreader'}
 old_names={'app':'knowhub-feishu-single-app-20261211',
 'frontend':'knowhub-feishu-v2-d6e99d894d3a-frontend-1',
 'docreader':'knowhub-feishu-v2-d6e99d894d3a-docreader-1'}
 frozen_bases={key:stage['images'][key]['base_image'] for key in old_names}
 if REPLACE_SHA:
  assert len(REPLACE_SHA)==40 and all(c in '0123456789abcdef' for c in REPLACE_SHA)
  old_names={key:'knowhub-asset-p0-'+key+'-'+REPLACE_SHA[:12] for key in old_names}
 old={key:inspect(value) for key,value in old_names.items()}
 # This entry point is bounded to the retained test stack, never arbitrary
 # compose projects, host paths, databases, containers or service names.
 assert frozen_bases['app']=='sha256:a2121206cb374c0f72af8e34c71c5a5dc9ae1d8df2c2428975999daaadff2a74'
 for key,record in old.items():
  if REPLACE_SHA:
   assert record['Config']['Labels'].get('knowhub.asset-application')==REPLACE_SHA
  else:assert stage['images'][key]['base_image']==record['Image']
  assert record['State']['Running'] != bool(RESUME)
  image=json.loads(run(['docker','image','inspect',stage['images'][key]['id']]))[0]
  assert image['Config']['Labels']['org.opencontainers.image.revision']==SHA
 env=dict(item.split('=',1) for item in old['app']['Config']['Env'] if '=' in item)
 assert env.get('DB_DRIVER') in ['postgres','postgresql','']
 assert env.get('DB_NAME') and env.get('REDIS_ADDR')
 # Select a genuinely unused DB in this stack's dedicated Redis. Old Asynq
 # keys, active/retry deliveries and task evidence remain untouched.
 redis='knowhub-feishu-single-redis-20261211'
 old_db=int(env.get('REDIS_DB') or '0')
 def dbsize(number):
  commands=''
  if env.get('REDIS_PASSWORD'):commands+='AUTH '+json.dumps(env['REDIS_PASSWORD'],ensure_ascii=False)+'\n'
  commands+='SELECT '+str(number)+'\nDBSIZE\n'
  response=run(['docker','exec','-i',redis,'redis-cli','--raw'],input=commands.encode()).decode().splitlines()
  assert not any('ERR' in line or 'NOAUTH' in line for line in response)
  return int(response[-1])
 if REPLACE_SHA:
  # Once a protected application owns the queue, upgrades reuse it. Version
  # fences/retries remain effective across replacement; never abandon jobs.
  new_db=old_db
  result['legacy_redis']={'db':old_db,'keys_before':dbsize(old_db)}
 elif RESUME:
  new_db=prior['new_redis_db'];assert new_db!=old_db and dbsize(new_db)==0
 else:
  result['legacy_redis']={'db':old_db,'keys_before':dbsize(old_db)}
  candidates=[number for number in range(15,-1,-1) if number!=old_db and dbsize(number)==0]
  assert candidates,'no unused Redis DB; never clear old queues to make room'
  new_db=candidates[0]
 result['new_redis_db']=new_db
 mysql_before=run(['systemctl','show','mysql.service','--property=MainPID','--value']).decode().strip()
 result['mysql_pid_before']=mysql_before
 # A consistent backup is retained privately. It is evidence and a recovery
 # aid, never authorization to restore historical business data.
 pg='knowhub-feishu-v2-d6e99d894d3a-postgres-1'
 backup=root/'pre-p0-test-database.dump'
 if RESUME:
  assert hashlib.sha256(backup.read_bytes()).hexdigest()==prior['database_backup_sha256']
 else:
  descriptor=os.open(backup,os.O_WRONLY|os.O_CREAT|os.O_EXCL,0o600)
  with os.fdopen(descriptor,'wb') as output:
   run(['docker','exec',pg,'sh','-c','exec pg_dump -U "$POSTGRES_USER" -d "$1" -Fc','backup',env['DB_NAME']],
       timeout=300,output=output)
 result['database_backup_sha256']=hashlib.sha256(backup.read_bytes()).hexdigest()
 save()
 for key in ['app','frontend','docreader']:
  record=old[key]
  if RESUME:
   assert not record['State']['Running'] and record['HostConfig']['RestartPolicy']['Name']=='no'
   continue
  # Old image may not be restarted automatically after new retention data.
  api('POST','/containers/'+record['Id']+'/update',{'RestartPolicy':{'Name':'no'}})
  api('POST','/containers/'+record['Id']+'/stop?t=45')
  assert not inspect(record['Id'])['State']['Running']
  result['stopped_legacy_workers'].append({'component':key,'id':record['Id'],
   'image':record['Image'],'prior_restart_policy':record['HostConfig']['RestartPolicy']});save()
 new_names={key:'knowhub-asset-p0-'+key+'-'+SHA[:12] for key in old}
 for key in ['docreader','app','frontend']:
  record=old[key];config=record['Config'];settings=record['HostConfig'].copy()
  values=dict(item.split('=',1) for item in config.get('Env',[]) if '=' in item)
  values['KNOWHUB_SOURCE_SHA']=SHA
  if key=='app':
   values.update(REDIS_DB=str(new_db),FEISHU_SYNC_SOURCE_SHA=SHA)
   if values.get('FEISHU_SYNC_SAFETY_MODE','automatic') in ('','automatic'):
    # Automatic admission compares the real Asynq host:PID identity. A source
    # revision is an image identity, never a replacement for a live consumer.
    values.update(FEISHU_SYNC_WORKER_ID='',FEISHU_SYNC_EXPECTED_WORKERS='')
   if not REPLACE_SHA:
    values.update(REDIS_PREFIX='asset-p0-'+SHA[:12]+':',WEKNORA_REDIS_NAMESPACE='asset-p0-'+SHA[:12])
  if key=='frontend':values.update(APP_HOST=new_names['app'],APP_PORT='8080')
  settings.update(RestartPolicy={'Name':'unless-stopped'},Memory=4*1024**3 if key!='frontend' else 512*1024**2,
   MemorySwap=4*1024**3 if key!='frontend' else 512*1024**2,NanoCpus=2*10**9 if key!='frontend' else 10**9,PidsLimit=512)
  # Reuse the existing stack's mounts, endpoints and stable aliases. Old
  # endpoints are stopped; no old Worker shares the new queue DB.
  networks={}
  for name,network in record['NetworkSettings']['Networks'].items():
   aliases=list(dict.fromkeys([*(network.get('Aliases') or []),old_names[key],new_names[key]]))
   networks[name]={'Aliases':aliases}
  body={field:config[field] for field in ['User','ExposedPorts','Cmd','Healthcheck','Volumes',
    'WorkingDir','Entrypoint','StopSignal'] if config.get(field) is not None}
  primary=settings['NetworkMode']
  assert primary in networks
  body.update(Image=stage['images'][key]['id'],Env=[name+'='+value for name,value in values.items()],
   Labels={'knowhub.asset-application':SHA,'org.opencontainers.image.revision':SHA},HostConfig=settings,
   NetworkingConfig={'EndpointsConfig':{primary:networks[primary]}})
  created=api('POST','/containers/create?name='+urllib.parse.quote(new_names[key]),body)
  result['components'][key]={'id':created['Id'],'name':new_names[key],
   'image':stage['images'][key]['id'],'source_sha':SHA};save()
  # Docker API 1.41 accepts one endpoint during creation. Attach the other
  # retained stack networks explicitly before starting the container.
  for name,endpoint in networks.items():
   if name!=primary:
    api('POST','/networks/'+urllib.parse.quote(name,safe='')+'/connect',
     {'Container':created['Id'],'EndpointConfig':endpoint})
  api('POST','/containers/'+created['Id']+'/start')
 for attempt in range(60):
  try:
   with urllib.request.urlopen('http://127.0.0.1:28480/health',timeout=3) as response:
    if response.status==200:break
  except Exception:pass
  time.sleep(2)
 else:raise RuntimeError('new APP did not become healthy')
 for key,component in result['components'].items():
  for attempt in range(60):
   runtime=inspect(component['id'])
   assert runtime['State']['Running'] and runtime['Image']==component['image']
   component['health']=runtime['State'].get('Health',{}).get('Status','running')
   assert component['health']!='unhealthy'
   if component['health']!='starting':break
   time.sleep(2)
  else:raise RuntimeError('component readiness did not complete: '+key)
 # Nginx resolves static upstream names at reload. Keep all existing read-only
 # and proxy policies, while resolving the new containers' retained aliases.
 proxies=['knowhub-feishu-v2-d6e99d894d3a-entry-1',
  'knowhub-feishu-v2-d6e99d894d3a-entry-preview-1','knowhub-feishu-tls8443-20261211']
 for name in proxies:run(['docker','exec',name,'nginx','-t'])
 for name in proxies:run(['docker','exec',name,'nginx','-s','reload'])
 with urllib.request.urlopen('http://127.0.0.1:28481',timeout=5) as response:assert response.status==200
 result['legacy_redis']['keys_after']=dbsize(old_db)
 # TTL caches and graceful completion can reduce this count. It is diagnostic,
 # not proof that an unchanged count means tasks were preserved. This script
 # issues only AUTH/SELECT/DBSIZE to the old DB and never removes a task/key.
 result['mysql_pid_after']=run(['systemctl','show','mysql.service','--property=MainPID','--value']).decode().strip()
 assert result['mysql_pid_after']==mysql_before
 result['status']='PASS'
except Exception as error:
 result['status']='FAIL';result['error_type']=type(error).__name__
 if isinstance(error,(AssertionError,RuntimeError)):result['reason']=str(error)
 # Deliberately no automatic old-image rollback against protected data.
finally:
 result['finished_utc']=datetime.datetime.now(datetime.timezone.utc).isoformat();save()
'''


def start(sha, attempt='1', retry_preflight=False, resume_stopped=False, replace_sha=''):
    if len(sha) != 40 or any(c not in '0123456789abcdef' for c in sha):
        raise ValueError('exact source SHA required')
    from knowledge_asset_stage_application import target
    remote = target(sha, attempt)
    if replace_sha and (len(replace_sha) != 40 or any(c not in '0123456789abcdef' for c in replace_sha) or replace_sha == sha):
        raise ValueError('replacement requires a different exact protected application SHA')
    worker = ('ROOT=' + repr(remote) + '\nPARENT=' + repr(host.PARENT) + '\nSHA=' + repr(sha) +
              '\nGUARD=' + repr(host.resource_guard_source()) + '\nRESUME=' + repr(resume_stopped) +
              '\nREPLACE_SHA=' + repr(replace_sha) + '\n' + WORKER)
    with host.connect() as client:
        receipt = json.loads(host.execute(client, f"import pathlib\nprint((pathlib.Path({remote!r})/'result.json').read_text())", 15))
        if receipt.get('status') != 'PASS' or receipt.get('source_sha') != sha:
            raise ValueError('image staging is incomplete')
        filename = 'deploy.py'
        logname = 'deployment-launcher.log'
        if retry_preflight or resume_stopped:
            import uuid
            suffix = uuid.uuid4().hex
            filename = 'deploy-preflight-retry-' + suffix + '.py'
            logname = 'deployment-preflight-retry-' + suffix + '.log'
            host.execute(client, f"import pathlib,json\np=pathlib.Path({remote!r})\n"
                "r=p/'deployment.json'\nv=json.loads(r.read_text())\n"
                f"assert v['status']=='FAIL' and not v.get('components')\nassert bool(v.get('stopped_legacy_workers'))=={resume_stopped!r}\n"
                f"assert (p/'pre-p0-test-database.dump').exists()=={resume_stopped!r}\n"
                f"(p/('deployment-before-retry-'+{suffix!r}+'.json')).write_bytes(r.read_bytes())\n", 15)
        with client.open_sftp() as transfer:
            with transfer.open(remote + '/' + filename, 'wx') as output:
                output.write(worker)
        pid = host.execute(client, f"import pathlib,subprocess\np=pathlib.Path({remote!r})\n"
                           f"with (p/{logname!r}).open('xb') as log:\n"
                           f" child=subprocess.Popen(['python3',str(p/{filename!r})],stdout=log,stderr=log,start_new_session=True)\n"
                           "print(child.pid)\n", 15).strip()
    print(json.dumps({'source_sha': sha, 'remote': remote, 'pid': pid, 'status': 'RUNNING'}))


def expected_schema(sha):
    if len(sha) != 40 or any(c not in '0123456789abcdef' for c in sha):
        raise ValueError('exact source SHA required')
    listing = subprocess.run(
        ['git', 'ls-tree', '--name-only', sha + ':migrations/versioned'],
        cwd=host.ROOT, text=True, capture_output=True, check=True,
    ).stdout.splitlines()
    versions = [int(name[:6]) for name in listing
                if name.endswith('.up.sql') and len(name) > 6 and name[:6].isdigit()]
    if not versions:
        raise ValueError('selected source has no versioned migrations')
    return str(max(versions))


def verify(sha, attempt):
    from knowledge_asset_stage_application import target
    from knowledge_asset_acceptance import PRIVATE, crypto, client
    import datetime
    import pathlib
    remote = target(sha, attempt)
    schema = expected_schema(sha)
    code = f"ROOT={remote!r}\n" + r'''
import subprocess,json,pathlib
root=pathlib.Path(ROOT);r=json.loads((root/'deployment.json').read_text())
rows=[]
refresh_path=root.parent/('asset-worker-identity-'+r['source_sha'][:12])/'receipt.json'
refresh=json.loads(refresh_path.read_text()) if refresh_path.exists() else None
refresh_preflight_rejected=False
if refresh and refresh.get('status')=='FAIL':
 # A legacy corrective attempt can reject an already-automatic deployment
 # before it identifies or creates any component. Retain that failed receipt;
 # all real runtime, image, identity and old-worker checks still run below.
 assert refresh['source_sha']==r['source_sha'] and refresh.get('error_type')=='AssertionError'
 assert not refresh.get('old_app_id') and not refresh.get('new_app_id')
 refresh_preflight_rejected=True;refresh=None
for key,c in r['components'].items():
 if key=='app' and refresh:
  assert refresh['status']=='PASS' and refresh['source_sha']==r['source_sha']
  assert refresh['old_app_id']==c['id'] and refresh['image']==c['image']
  prior=json.loads(subprocess.check_output(['docker','inspect',c['id']]))[0]
  current=json.loads(subprocess.check_output(['docker','inspect',refresh['new_app_id']]))[0]
  before=dict(v.split('=',1) for v in prior['Config']['Env'] if '=' in v)
  after=dict(v.split('=',1) for v in current['Config']['Env'] if '=' in v)
  before.update(FEISHU_SYNC_WORKER_ID='',FEISHU_SYNC_EXPECTED_WORKERS='')
  assert before==after and prior['Image']==current['Image']
  assert not prior['State']['Running'] and prior['HostConfig']['RestartPolicy']['Name']=='no'
  c=dict(c,id=refresh['new_app_id'])
 x=json.loads(subprocess.check_output(['docker','inspect',c['id']]))[0]
 assert x['Image']==c['image']
 row={'component':key,'container_id':x['Id'],'image':x['Image'],'running':x['State']['Running'],
  'health':x['State'].get('Health',{}).get('Status'),'source_sha':x['Config']['Labels']['org.opencontainers.image.revision']}
 if key=='app':
  runtime_env=dict(v.split('=',1) for v in x['Config']['Env'] if '=' in v)
  assert runtime_env.get('FEISHU_SYNC_SOURCE_SHA')==r['source_sha']
  assert int(runtime_env.get('REDIS_DB') or '0')==r['new_redis_db']
  if runtime_env.get('FEISHU_SYNC_SAFETY_MODE','automatic') in ('','automatic'):
   assert not runtime_env.get('FEISHU_SYNC_WORKER_ID') and not runtime_env.get('FEISHU_SYNC_EXPECTED_WORKERS')
   row['worker_identity_mode']='automatic-host-pid'
  row['redis_db']=r['new_redis_db']
  row['entrypoint']=x['Path'];row['working_directory']=x['Config']['WorkingDir']
  row['binary_sha256']=subprocess.check_output(['docker','exec',c['id'],'sha256sum','/app/WeKnora'],text=True).split()[0]
 rows.append(row)
old=[]
for c in r['stopped_legacy_workers']:
 x=json.loads(subprocess.check_output(['docker','inspect',c['id']]))[0]
 old.append({'id':c['id'],'running':x['State']['Running'],'restart_policy':x['HostConfig']['RestartPolicy']['Name']})
if refresh:
 old.append({'id':prior['Id'],'running':prior['State']['Running'],
  'restart_policy':prior['HostConfig']['RestartPolicy']['Name']})
print(json.dumps({'components':rows,'old_components':old,'mysql_pid_before':r['mysql_pid_before'],
 'legacy_identity_refresh_rejected_before_mutation':refresh_preflight_rejected,
 'mysql_pid':subprocess.check_output(['systemctl','show','mysql.service','--property=MainPID','--value'],text=True).strip()}))
'''
    with host.connect() as connection:
        result = json.loads(host.execute(connection, code, 20))
    state = json.loads(crypto.crypt(PRIVATE.read_bytes(), False))
    response = client(state).get(state['base_url'] + '/api/v1/system/info', timeout=10)
    response.raise_for_status()
    info = response.json()
    info = info.get('data', info)
    result['api_runtime'] = {key: info.get(key) for key in ['version', 'commit_id', 'db_version']}
    result['expected_db_version'] = schema
    result['source_sha'] = sha
    result['scope'] = 'current runtime identity and readiness; business E2E is separate'
    result['status'] = 'PASS' if (
        len(result['components']) == 3 and all(row['running'] and row['health'] not in ['starting', 'unhealthy']
        and row['source_sha'] == sha for row in result['components'])
        and all(not row['running'] and row['restart_policy'] == 'no' for row in result['old_components'])
        and info.get('commit_id') == sha and info.get('db_version') == schema
        and result['mysql_pid'] == result['mysql_pid_before']) else 'FAIL'
    result['observed_utc'] = datetime.datetime.now(datetime.timezone.utc).isoformat()
    destination = host.ROOT / 'docs/development/knowledge-asset-protection/evidence/application-deployment-verification.json'
    destination.write_text(json.dumps(result, indent=2) + '\n', encoding='utf8')
    print(json.dumps(result))


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('sha')
    parser.add_argument('--status', action='store_true')
    parser.add_argument('--attempt', default='1')
    parser.add_argument('--retry-preflight', action='store_true')
    parser.add_argument('--resume-stopped', action='store_true')
    parser.add_argument('--verify', action='store_true')
    parser.add_argument('--replace-source-sha', default='')
    arguments = parser.parse_args()
    if arguments.verify:
        verify(arguments.sha, arguments.attempt)
    elif arguments.status:
        from knowledge_asset_stage_application import receipt
        receipt(arguments.sha, deployment=True, attempt=arguments.attempt)
    else:
        start(arguments.sha, arguments.attempt, arguments.retry_preflight, arguments.resume_stopped,
              arguments.replace_source_sha)
