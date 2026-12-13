"""Read-only readiness counts; never reads tokens, identities or document bodies."""
import importlib.util
import json
from pathlib import Path

ROOT = Path(__file__).resolve().parents[3]
spec = importlib.util.spec_from_file_location("test_host", ROOT / "scripts/ops/upstream_v091_test_host.py")
host = importlib.util.module_from_spec(spec)
spec.loader.exec_module(host)
REMOTE = r'''
import datetime,json,os,re,socket,subprocess
assert socket.gethostname()=='aqyfzx10' and os.geteuid()==1000
app_name='knowhub-feishu-single-app-20261211'
pg_name='knowhub-feishu-v2-d6e99d894d3a-postgres-1'
records=json.loads(subprocess.check_output(['docker','inspect',app_name,pg_name],timeout=15))
app,pg=records
environment=dict(v.split('=',1) for v in app['Config']['Env'] if '=' in v)
database=environment['DB_NAME']
assert re.fullmatch('[A-Za-z0-9_.-]{1,128}',database)
shared=set(app['NetworkSettings']['Networks']) & set(pg['NetworkSettings']['Networks'])
aliases={pg['Name'].lstrip('/')}
for network in shared:
 aliases.update(pg['NetworkSettings']['Networks'][network].get('Aliases') or [])
assert shared and environment['DB_HOST'] in aliases and environment.get('DB_PORT','5432')=='5432'
sql="""BEGIN READ ONLY;
SET LOCAL statement_timeout='5s';
SELECT json_build_object(
 'schema',(SELECT json_agg(x) FROM (SELECT version,dirty FROM schema_migrations) x),
 'sources',(SELECT json_agg(x) FROM (SELECT type,count(*) FROM data_sources GROUP BY type) x),
 'oauth',(SELECT json_build_object('connections',count(*),
   'access_valid',count(*) FILTER(WHERE expires_at>now()),
   'refresh_valid',count(*) FILTER(WHERE refresh_expires_at>now())) FROM feishu_connections),
 'documents',(SELECT json_agg(x) FROM (SELECT file_type,parse_status,count(*) FROM knowledges
   WHERE deleted_at IS NULL GROUP BY file_type,parse_status) x),
 'resources',(SELECT json_agg(x) FROM (SELECT provider,state,count(*) FROM resources GROUP BY provider,state) x)
);
ROLLBACK;"""
shell='unset PGHOSTADDR PGSERVICE PGSERVICEFILE PGOPTIONS PGDATABASE PGUSER PGHOST PGPORT PGAPPNAME PGPASSFILE; exec psql -X -qAt -w -h /var/run/postgresql -U "$POSTGRES_USER" -d "$1" -v ON_ERROR_STOP=1'
p=subprocess.run(['docker','exec','-i','--user','postgres',
 pg_name,'sh','-c',shell,'asset-readiness',database],input=sql,
 capture_output=True,text=True,timeout=30)
if p.returncode:raise RuntimeError('read-only test readiness query failed')
result=json.loads(p.stdout.strip())
result.update(mode='READ_ONLY',target_application=app_name,target_database=database,
 observed_utc=datetime.datetime.now(datetime.timezone.utc).isoformat())
print(json.dumps(result))
'''

if __name__ == "__main__":
    with host.connect() as client:
        result = json.loads(host.execute(client, REMOTE, 45))
    destination = Path(__file__).parent / "evidence/test-readiness.json"
    destination.write_text(json.dumps(result, indent=2) + "\n", encoding="utf8")
    print(json.dumps(result))
