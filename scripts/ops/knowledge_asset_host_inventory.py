"""Read-only container dependency inventory; never outputs environment secrets."""
import argparse
from collections import Counter
import json
from pathlib import Path
import re

import upstream_v091_test_host as host

REMOTE = r'''
import datetime,json,os,pathlib,socket,subprocess
assert socket.gethostname()=='aqyfzx10' and os.geteuid()==1000
def docker(*args):
 return subprocess.check_output(['docker',*args],text=True,timeout=60)
ids=docker('ps','-aq').split()
raw=json.loads(docker('inspect',*ids)) if ids else []
containers=[]
for c in raw:
 env=dict(e.split('=',1) for e in c['Config'].get('Env',[]) if '=' in e)
 labels=c['Config'].get('Labels') or {}
 containers.append(dict(id=c['Id'],name=c['Name'].lstrip('/'),image_id=c['Image'],
 image=c['Config']['Image'],state=c['State']['Status'],health=c['State'].get('Health',{}).get('Status'),
 restart=c['HostConfig']['RestartPolicy']['Name'],
 project=labels.get('com.docker.compose.project'),service=labels.get('com.docker.compose.service'),
 compose_files=labels.get('com.docker.compose.project.config_files'),
 mounts=[dict(type=m['Type'],source=m['Source'],target=m['Destination'],rw=m['RW']) for m in c['Mounts']],
 networks={k:dict(aliases=v.get('Aliases'),ip=v.get('IPAddress')) for k,v in c['NetworkSettings']['Networks'].items()},
 ports=c['NetworkSettings']['Ports'],
 database={k:env[k] for k in ['DB_DRIVER','DB_HOST','DB_PORT','DB_NAME','REDIS_ADDR','DOCREADER_ADDR'] if k in env}))
images=[json.loads(l) for l in docker('image','ls','--no-trunc','--format','{{json .}}').splitlines()]
print(json.dumps(dict(observed_utc=datetime.datetime.now(datetime.timezone.utc).isoformat(),
 hostname=socket.gethostname(),containers=containers,images=images,
 disk=dict(zip(['total','used','free'],__import__('shutil').disk_usage('/mnt/sata0'))),
 io_pressure=pathlib.Path('/proc/pressure/io').read_text())))
'''

if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--name', default='host-consolidation-inventory')
    args = parser.parse_args()
    if not re.fullmatch('[a-z0-9-]+', args.name):
        raise SystemExit('invalid snapshot name')
    destination = host.ROOT / ('docs/development/knowledge-asset-protection/evidence/local/'+args.name+'.json')
    if destination.exists():
        raise SystemExit('snapshot exists; choose a new receipt name')
    with host.connect() as client:
        result = json.loads(host.execute(client, REMOTE, 90))
    destination.parent.mkdir(exist_ok=True)
    destination.write_text(json.dumps(result, indent=2) + '\n', encoding='utf8')
    print(json.dumps(dict(states=dict(Counter(c['state'] for c in result['containers'])),
        running=[c['name'] for c in result['containers'] if c['state']=='running'],
        images=len(result['images']), disk=result['disk'], io_pressure=result['io_pressure'])))
