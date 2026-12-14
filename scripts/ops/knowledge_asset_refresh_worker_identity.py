"""Correct only this test APP's automatic Asynq identity; retain image and jobs."""
import argparse
import json

import upstream_v091_test_host as host


REMOTE = r'''
import datetime,http.client,json,os,pathlib,socket,subprocess,time,urllib.parse,urllib.request
assert socket.gethostname()=='aqyfzx10' and os.geteuid()==1000
root=pathlib.Path(PARENT)/('asset-worker-identity-'+SHA[:12])
root.mkdir(mode=0o700,exist_ok=False)
receipt={'source_sha':SHA,'status':'RUNNING','scope':'test APP automatic consumer identity only',
 'started_utc':datetime.datetime.now(datetime.timezone.utc).isoformat()}
def save():
 p=root/'receipt.next.json';p.write_text(json.dumps(receipt,indent=2));p.replace(root/'receipt.json')
def run(args):
 p=subprocess.run(args,stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=60)
 if p.returncode:raise RuntimeError('command failed: '+args[0])
 return p.stdout
def inspect(name):return json.loads(run(['docker','inspect',name]))[0]
class Engine(http.client.HTTPConnection):
 def __init__(self):super().__init__('localhost',timeout=90)
 def connect(self):
  self.sock=socket.socket(socket.AF_UNIX,socket.SOCK_STREAM);self.sock.connect('/var/run/docker.sock')
def api(method,path,body=None):
 c=Engine()
 try:
  c.request(method,'/v1.41'+path,json.dumps(body).encode() if body is not None else None,
   {'Content-Type':'application/json'})
  r=c.getresponse();data=r.read()
  if r.status>=300:raise RuntimeError('Docker API rejected operation: '+str(r.status))
  return json.loads(data) if data else None
 finally:c.close()
save()
try:
 ns={'__name__':'identity_admission'};exec(GUARD,ns)
 lease=ns['acquire_execution_lease'](PARENT)
 receipt['admission']=ns['require_admission']('start',1024**3,1024**3)
 name='knowhub-asset-p0-app-'+SHA[:12];old=inspect(name)
 assert old['State']['Running'] and old['Config']['Labels']['knowhub.asset-application']==SHA
 assert old['Config']['Labels']['org.opencontainers.image.revision']==SHA
 env=dict(v.split('=',1) for v in old['Config']['Env'] if '=' in v)
 assert env.get('FEISHU_SYNC_SAFETY_MODE','automatic') in ('','automatic')
 assert env.get('FEISHU_SYNC_WORKER_ID')=='asset-p0-'+SHA[:12]
 assert env.get('REDIS_DB')=='15' and env.get('FEISHU_SYNC_SOURCE_SHA')==SHA
 receipt.update(old_app_id=old['Id'],image=old['Image'],redis_db=15,
  mysql_pid_before=run(['systemctl','show','mysql.service','--property=MainPID','--value']).decode().strip())
 assert receipt['mysql_pid_before']!='0'
 env.update(FEISHU_SYNC_WORKER_ID='',FEISHU_SYNC_EXPECTED_WORKERS='')
 settings=old['HostConfig'].copy();settings['RestartPolicy']={'Name':'unless-stopped'}
 config=old['Config'];primary=settings['NetworkMode']
 networks={n:{'Aliases':v.get('Aliases') or []} for n,v in old['NetworkSettings']['Networks'].items()}
 assert primary in networks
 body={k:config[k] for k in ['User','ExposedPorts','Cmd','Healthcheck','Volumes','WorkingDir',
  'Entrypoint','StopSignal'] if config.get(k) is not None}
 body.update(Image=old['Image'],Env=[k+'='+v for k,v in env.items()],Labels=config['Labels'],
  HostConfig=settings,NetworkingConfig={'EndpointsConfig':{primary:networks[primary]}})
 created=api('POST','/containers/create?name='+name+'-identity-candidate',body)
 receipt['new_app_id']=created['Id'];save()
 for network,endpoint in networks.items():
  if network!=primary:api('POST','/networks/'+urllib.parse.quote(network,safe='')+'/connect',
   {'Container':created['Id'],'EndpointConfig':endpoint})
 api('POST','/containers/'+old['Id']+'/update',{'RestartPolicy':{'Name':'no'}})
 api('POST','/containers/'+old['Id']+'/stop?t=45')
 api('POST','/containers/'+old['Id']+'/rename?name='+name+'-pre-identity')
 api('POST','/containers/'+created['Id']+'/rename?name='+name)
 api('POST','/containers/'+created['Id']+'/start')
 for attempt in range(25):
  try:
   with urllib.request.urlopen('http://127.0.0.1:28480/health',timeout=2) as response:
    if response.status==200:break
  except Exception:pass
  time.sleep(1)
 else:raise RuntimeError('APP readiness failed; no old binary fallback')
 current=inspect(name)
 assert current['Image']==old['Image'] and current['State']['Running']
 assert not inspect(old['Id'])['State']['Running']
 for proxy in ['knowhub-feishu-v2-d6e99d894d3a-entry-1',
  'knowhub-feishu-v2-d6e99d894d3a-entry-preview-1','knowhub-feishu-tls8443-20261211']:
  run(['docker','exec',proxy,'nginx','-t']);run(['docker','exec',proxy,'nginx','-s','reload'])
 receipt['mysql_pid_after']=run(['systemctl','show','mysql.service','--property=MainPID','--value']).decode().strip()
 assert receipt['mysql_pid_after']==receipt['mysql_pid_before']
 receipt['runtime_hostname']=current['Config']['Hostname']
 receipt['status']='PASS'
except Exception as error:
 receipt.update(status='FAIL',error_type=type(error).__name__,reason=str(error));raise
finally:
 receipt['finished_utc']=datetime.datetime.now(datetime.timezone.utc).isoformat();save()
print(json.dumps(receipt))
'''


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('sha')
    parser.add_argument('--status', action='store_true')
    args = parser.parse_args()
    assert len(args.sha) == 40 and all(c in '0123456789abcdef' for c in args.sha)
    with host.connect() as client:
        if args.status:
            path = host.PARENT + '/asset-worker-identity-' + args.sha[:12] + '/receipt.json'
            code = 'import pathlib;print(pathlib.Path(' + repr(path) + ').read_text())'
        else:
            code = 'SHA=' + repr(args.sha) + '\nPARENT=' + repr(host.PARENT) + \
                '\nGUARD=' + repr(host.resource_guard_source()) + '\n' + REMOTE
        result = json.loads(host.execute(client, code, 150))
    destination = host.ROOT / 'docs/development/knowledge-asset-protection/evidence/worker-identity-refresh.json'
    destination.write_text(json.dumps(result, indent=2) + '\n', encoding='utf8')
    print(json.dumps(result))
