"""Renew only the pinned loopback test MCP proxy certificate and retain the old proxy.

Uses a dedicated short-lived test CA, never OS trust or production certificates.
The existing readonly nginx configuration, upstream, credentials and ports stay
identical. Original certificate files are never rewritten.
"""
import argparse
import json

import upstream_v091_test_host as host


REMOTE = r'''
import datetime,hashlib,http.client,json,os,pathlib,socket,subprocess,urllib.parse
assert socket.gethostname()=='aqyfzx10' and os.geteuid()==1000
namespace={'__name__':'asset_tls_resource_guard'};exec(GUARD,namespace)
lease=namespace['acquire_execution_lease'](PARENT)
admission=namespace['require_admission']('start',512*1024**2,512*1024**2)
suffix='' if ATTEMPT=='1' else '-attempt-'+ATTEMPT
root=pathlib.Path(PARENT)/('asset-test-tls-'+SHA[:12]+suffix)
assert root.parent==pathlib.Path(PARENT) and not root.is_symlink()
assert not root.exists(), 'inspect the existing certificate attempt instead of replaying it'
root.mkdir(mode=0o700);runtime=root/'runtime';runtime.mkdir(mode=0o700)
result={'source_sha':SHA,'status':'RUNNING','scope':'pinned test loopback TLS certificate only',
 'admission':admission,'server_name':'knowhub.ruijie.com.cn'}
def save():
 (root/'receipt.json').write_text(json.dumps(result,indent=2))
def run(args,timeout=45,input=None):
 p=subprocess.run(args,input=input,stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=timeout)
 if p.returncode:raise RuntimeError('bounded test TLS command failed: '+args[0])
 return p.stdout
def inspect(name):return json.loads(run(['docker','inspect',name]))[0]
class Engine(http.client.HTTPConnection):
 def __init__(self):super().__init__('localhost',timeout=60)
 def connect(self):
  self.sock=socket.socket(socket.AF_UNIX,socket.SOCK_STREAM);self.sock.connect('/var/run/docker.sock')
def api(method,path,body=None):
 connection=Engine()
 try:
  data=json.dumps(body).encode() if body is not None else None
  connection.request(method,'/v1.41'+path,data,{'Content-Type':'application/json'})
  response=connection.getresponse();content=response.read()
  if response.status>=300:raise RuntimeError('Docker test TLS operation rejected: '+str(response.status))
  return json.loads(content) if content else None
 finally:connection.close()
save()
try:
 name='knowhub-feishu-tls8443-20261211';old=inspect(name)
 assert old['State']['Running']
 assert old['HostConfig']['PortBindings']=={'8443/tcp':[{'HostIp':'127.0.0.1','HostPort':'28443'}]}
 mysql=run(['systemctl','show','mysql.service','--property=MainPID','--value']).decode().strip()
 result['mysql_pid_before']=mysql;result['old_proxy_id']=old['Id']
 original=run(['docker','exec',name,'nginx','-T'])
 assert b'server_name knowhub.ruijie.com.cn;' in original
 result['original_nginx_sha256']=hashlib.sha256(original).hexdigest()
 old_certificate=run(['docker','exec',name,'cat','/etc/knowhub/mcp-tls/fullchain.pem'])
 result['original_certificate_sha256']=hashlib.sha256(old_certificate).hexdigest()
 result['original_validity']=run(['openssl','x509','-noout','-dates'],input=old_certificate).decode().splitlines()
 # An explicit minimal config avoids inherited host x509 extensions being
 # duplicated by -addext (older OpenSSL rejects those trust anchors).
 ca_config=root/'ca.cnf'
 ca_config.write_text('[req]\nprompt=no\ndistinguished_name=dn\nx509_extensions=v3_ca\n'
  '[dn]\nCN=KnowHub Asset P0 Isolated Test CA\n[v3_ca]\nbasicConstraints=critical,CA:TRUE\n'
  'keyUsage=critical,keyCertSign,cRLSign\nsubjectKeyIdentifier=hash\nauthorityKeyIdentifier=keyid:always\n')
 run(['openssl','req','-x509','-newkey','rsa:2048','-nodes','-sha256','-days','30',
  '-config',str(ca_config),'-keyout',str(root/'ca-key.pem'),'-out',str(root/'ca.pem')])
 run(['openssl','req','-new','-newkey','rsa:2048','-nodes','-sha256',
  '-subj','/CN=knowhub.ruijie.com.cn','-keyout',str(runtime/'privkey.pem'),'-out',str(root/'server.csr')])
 extension=root/'server.ext'
 extension.write_text('basicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature,keyEncipherment\n'
  'extendedKeyUsage=serverAuth\nsubjectAltName=DNS:knowhub.ruijie.com.cn\n')
 run(['openssl','x509','-req','-sha256','-days','30','-in',str(root/'server.csr'),
  '-CA',str(root/'ca.pem'),'-CAkey',str(root/'ca-key.pem'),'-CAcreateserial',
  '-extfile',str(extension),'-out',str(root/'server.pem')])
 for key in [root/'ca-key.pem',runtime/'privkey.pem']:key.chmod(0o600)
 (runtime/'fullchain.pem').write_bytes((root/'server.pem').read_bytes()+(root/'ca.pem').read_bytes())
 run(['openssl','verify','-CAfile',str(root/'ca.pem'),'-verify_hostname','knowhub.ruijie.com.cn',
  str(root/'server.pem')])
 result['ca_sha256']=hashlib.sha256((root/'ca.pem').read_bytes()).hexdigest()
 result['server_certificate_sha256']=hashlib.sha256((root/'server.pem').read_bytes()).hexdigest()
 result['validity']=run(['openssl','x509','-in',str(root/'server.pem'),'-noout','-dates']).decode().splitlines()
 config=old['Config'];settings=old['HostConfig'].copy();bindings=[];changed=0
 for binding in settings.get('Binds',[]):
  parts=binding.split(':');assert len(parts) in [2,3]
  if parts[1]=='/etc/knowhub/mcp-tls':parts[0]=str(runtime);changed+=1
  elif parts[1] in ['/etc/knowhub/mcp-tls/fullchain.pem','/etc/knowhub/mcp-tls/privkey.pem']:
   parts[0]=str(runtime/pathlib.PurePosixPath(parts[1]).name);changed+=1
  bindings.append(':'.join(parts))
 assert changed in [1,2], 'exact existing TLS mount required'
 settings.update(Binds=bindings,RestartPolicy={'Name':'unless-stopped'})
 networks={n:{'Aliases':v.get('Aliases') or []} for n,v in old['NetworkSettings']['Networks'].items()}
 primary=settings['NetworkMode'];assert primary in networks
 # Validate the new cert with the unchanged nginx config before stopping it.
 verifier='knowhub-asset-test-tls-check-'+SHA[:12]+suffix
 validation=['docker','create','--name',verifier,'--network',primary,'--memory','256m',
  '--memory-swap','256m','--cpus','1','--pids-limit','128']
 for binding in bindings:validation+=['-v',binding]
 validation+=['--entrypoint','nginx',old['Image'],'-t'];run(validation)
 for network in networks:
  if network!=primary:run(['docker','network','connect',network,verifier])
 run(['docker','start','-a',verifier])
 result['configuration_validation']='PASS';save()
 body={field:config[field] for field in ['User','ExposedPorts','Cmd','Healthcheck','Volumes',
  'WorkingDir','Entrypoint','StopSignal','Env'] if config.get(field) is not None}
 body.update(Image=old['Image'],HostConfig=settings,Labels=dict(config.get('Labels') or {},
  **{'knowhub.asset-test-tls':SHA}),NetworkingConfig={'EndpointsConfig':{primary:networks[primary]}})
 candidate='knowhub-asset-test-tls-'+SHA[:12]+suffix
 created=api('POST','/containers/create?name='+candidate,body);result['new_proxy_id']=created['Id'];save()
 for network,endpoint in networks.items():
  if network!=primary:api('POST','/networks/'+urllib.parse.quote(network,safe='')+'/connect',
   {'Container':created['Id'],'EndpointConfig':endpoint})
 api('POST','/containers/'+old['Id']+'/update',{'RestartPolicy':{'Name':'no'}})
 api('POST','/containers/'+old['Id']+'/stop?t=20')
 api('POST','/containers/'+old['Id']+'/rename?name='+name+'-pre-cert-'+SHA[:12]+suffix)
 api('POST','/containers/'+created['Id']+'/rename?name='+name)
 api('POST','/containers/'+created['Id']+'/start')
 current=inspect(name);assert current['State']['Running']
 after=run(['docker','exec',name,'nginx','-T'])
 assert original==after, 'readonly routes and upstream configuration must remain byte-identical'
 assert not inspect(old['Id'])['State']['Running']
 result['mysql_pid_after']=run(['systemctl','show','mysql.service','--property=MainPID','--value']).decode().strip()
 assert result['mysql_pid_after']==mysql and mysql!='0'
 result['readonly_configuration_sha256']=hashlib.sha256(after).hexdigest()
 result['status']='PASS'
except Exception as error:
 result['status']='FAIL';result['error']=str(error);raise
finally:
 result['finished_utc']=datetime.datetime.now(datetime.timezone.utc).isoformat();save()
print(json.dumps(result))
'''


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('sha')
    parser.add_argument('--attempt', default='1')
    parser.add_argument('--status', action='store_true')
    arguments = parser.parse_args()
    sha = arguments.sha
    assert len(sha) == 40 and all(c in '0123456789abcdef' for c in sha)
    assert arguments.attempt.isdigit() and 1 <= int(arguments.attempt) <= 9
    suffix = '' if arguments.attempt == '1' else '-attempt-' + arguments.attempt
    remote = host.PARENT + '/asset-test-tls-' + sha[:12] + suffix
    with host.connect() as client:
        if arguments.status:
            result = json.loads(host.execute(client,
                'import pathlib;print(pathlib.Path(' + repr(remote + '/receipt.json') + ').read_text())', 20))
        else:
            code = 'SHA=' + repr(sha) + '\nATTEMPT=' + repr(arguments.attempt) + \
                '\nPARENT=' + repr(host.PARENT) + '\nGUARD=' + \
                repr(host.resource_guard_source()) + '\n' + REMOTE
            result = json.loads(host.execute(client, code, 180))
        destination = host.ROOT / 'docs/development/knowledge-asset-protection/evidence/test-tls-renewal.json'
        destination.write_text(json.dumps(result, indent=2) + '\n', encoding='utf8')
        if result['status'] == 'PASS':
            # Public trust anchor only. Neither private key leaves the test host.
            ca = host.ROOT / 'docs/development/knowledge-asset-protection/evidence/local/asset-test-ca.pem'
            with client.open_sftp() as transfer:
                transfer.get(remote + '/ca.pem', str(ca))
        print(json.dumps(result))
