"""Synthetic-only fixture counts and closed planner defaults; never private SQL."""
import json,time
from plan_diagnostics import decode,number,PlanFailure
def observe(execute,global_deadline):
 groups=','.join('('+str(i)+",'synthetic-doc-"+str(i)+"')" for i in range(1,5))
 sql="BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY; SET LOCAL statement_timeout=8000; SET LOCAL lock_timeout=2000; WITH g(position,knowledge) AS (VALUES "+groups+") SELECT json_build_object('groups',(SELECT json_agg(r ORDER BY position) FROM (SELECT g.position,(SELECT count(*) FROM chunks) AS total_rows,count(c.id) AS knowledge_rows,count(c.id) FILTER(WHERE c.tenant_id=1 AND c.deleted_at IS NULL) AS eligible_rows,count(c.id) FILTER(WHERE c.tenant_id=1 AND c.deleted_at IS NULL AND c.is_enabled) AS enabled_rows FROM g LEFT JOIN chunks c ON c.knowledge_id=g.knowledge GROUP BY g.position) r),'planner',json_build_object('seqscan',current_setting('enable_seqscan')='on','indexscan',current_setting('enable_indexscan')='on','indexonlyscan',current_setting('enable_indexonlyscan')='on','bitmapscan',current_setting('enable_bitmapscan')='on','random_page_cost',current_setting('random_page_cost')::float8,'seq_page_cost',current_setting('seq_page_cost')::float8,'cpu_tuple_cost',current_setting('cpu_tuple_cost')::float8)); COMMIT;"
 left=global_deadline-time.monotonic()
 if left<=0:raise PlanFailure('FIXTURE_GLOBAL_DEADLINE')
 r=execute(sql.encode(),min(20,left))
 if r.returncode!=0 or r.stderr:raise PlanFailure('FIXTURE_OBSERVATION_CLIENT')
 value=decode(r.stdout)
 if type(value) is not dict or type(value.get('groups')) is not list or len(value['groups'])!=4 or [x.get('position') for x in value['groups']]!=[1,2,3,4]:raise PlanFailure('FIXTURE_OBSERVATION_SHAPE')
 for x in value['groups']:
  for k in ('position','total_rows','knowledge_rows','eligible_rows','enabled_rows'):number(x[k],True)
  if not 0<=x['enabled_rows']<=x['eligible_rows']<=x['knowledge_rows']<=x['total_rows']:raise PlanFailure('FIXTURE_COUNTS_INVALID')
  x['candidate_fraction']=x['eligible_rows']/x['total_rows'] if x['total_rows'] else 0
 p=value.get('planner',{})
 for k in ('seqscan','indexscan','indexonlyscan','bitmapscan'):
  if p.get(k) is not True:raise PlanFailure('PLANNER_DEFAULTS_DRIFT')
 for k in ('random_page_cost','seq_page_cost','cpu_tuple_cost'):number(p[k])
 return value
