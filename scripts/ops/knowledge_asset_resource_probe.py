"""Read-only physical-resource evidence for this task's newly created fixtures.

Only the pinned test stack is permitted. No SQL writes, queue changes, filesystem
cleanup or historical business resources are performed by this probe.
"""
import json
import uuid

import upstream_v091_test_host as host


def probe(state, source_sha):
    assert len(source_sha) == 40 and all(c in '0123456789abcdef' for c in source_sha)
    kb = str(uuid.UUID(state['asset_kb_id']))
    ids = [str(uuid.UUID(row['id'])) for row in state['asset_documents'].values()]
    query_ids = ','.join("'" + value + "'" for value in ids)
    # All identifiers below are canonical UUIDs from our private fixture state.
    sql = "BEGIN READ ONLY; SELECT COALESCE(json_agg(row_to_json(f)), '[]'::json) FROM (" + \
        "SELECT DISTINCT r.id,r.provider,r.physical_path,r.storage_backend_id," + \
        "b.owner_id AS knowledge_id,b.relation,COALESCE(sb.config->>'path_prefix','') AS path_prefix FROM resources r " + \
        "JOIN resource_bindings b ON b.resource_id=r.id AND b.owner_type='knowledge' " + \
        "JOIN knowledges k ON k.id=b.owner_id AND k.tenant_id=b.tenant_id " + \
        "LEFT JOIN storage_backends sb ON sb.id=r.storage_backend_id AND sb.tenant_id=r.tenant_id " + \
        "WHERE k.tenant_id=10031 AND k.knowledge_base_id='" + kb + "' AND k.id IN (" + query_ids + \
        ") ORDER BY r.id,b.owner_id,b.relation) f; COMMIT;"
    code = r'''
import json,subprocess,posixpath,socket,os
assert socket.gethostname()=='aqyfzx10' and os.geteuid()==1000
def run(args,**kwargs):
 p=subprocess.run(args,stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=30,**kwargs)
 if p.returncode:raise RuntimeError('bounded resource probe failed: '+args[0])
 return p.stdout
app='knowhub-asset-p0-app-'+SHA[:12]
record=json.loads(run(['docker','inspect',app]))[0]
assert record['State']['Running'] and record['Config']['Labels']['knowhub.asset-application']==SHA
env=dict(v.split('=',1) for v in record['Config']['Env'] if '=' in v)
command=['docker','exec','-i','knowhub-feishu-v2-d6e99d894d3a-postgres-1',
 'sh','-c','exec psql -X -qAt -U "$POSTGRES_USER" -d "$1" -v ON_ERROR_STOP=1','probe',env['DB_NAME']]
resources=json.loads(run(command,input=SQL.encode()))
out=[]
for resource in resources:
 assert resource['knowledge_id'] in IDS
 if resource['provider']!='local':
  out.append({'resource_id':resource['id'],'knowledge_id':resource['knowledge_id'],
   'relation':resource['relation'],'status':'NOT_RUN','reason':'non-local storage needs provider integrity probe'})
  continue
 path=resource['physical_path']
 if path.startswith('storage:'):
  backend,path=path[len('storage:'):].lstrip('/').split('/',1)
  assert backend==resource['storage_backend_id']
 base=env.get('LOCAL_STORAGE_BASE_DIR','')
 assert posixpath.isabs(base)
 prefix=resource['path_prefix']
 assert not posixpath.isabs(prefix) and '..' not in prefix.split('/')
 base=posixpath.normpath(posixpath.join(base,prefix))
 if path.startswith('local:'):path=posixpath.join(base,path[len('local:'):].lstrip('/'))
 if not posixpath.isabs(path):
  duplicate=base.strip('/')+'/'
  if path.startswith(duplicate):path=path[len(duplicate):]
  path=posixpath.join(base,path)
 assert '..' not in path.split('/') and path.startswith(base.rstrip('/')+'/')
 assert any(path.startswith(m['Destination'].rstrip('/')+'/') for m in record['Mounts'])
 digest=run(['docker','exec',app,'sha256sum','--',path]).decode().split()[0]
 size=int(run(['docker','exec',app,'stat','-c','%s','--',path]))
 out.append({'resource_id':resource['id'],'knowledge_id':resource['knowledge_id'],
  'relation':resource['relation'],'storage_backend_id':resource['storage_backend_id'],
  'sha256':digest,'size':size,'status':'PASS'})
print(json.dumps({'source_sha':SHA,'scope':'read-only exact fixture resources and original bindings','resources':out}))
'''
    with host.connect() as client:
        return json.loads(host.execute(client, 'SHA=' + repr(source_sha) + '\nSQL=' + repr(sql) +
                                       '\nIDS=' + repr(ids) + '\n' + code, 120))
