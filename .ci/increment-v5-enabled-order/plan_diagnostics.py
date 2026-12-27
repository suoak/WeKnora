"""Closed synthetic PG17 EXPLAIN observations; never returns SQL or raw plans."""
import json,math,re,subprocess,time
QUERY_CLASSES=('identity_gate','phase_summary','durable_queue','block_delta','index_probe')
RELATIONS={'knowledges':'KNOWLEDGE','knowledge_processing_spans':'SPAN','task_pending_ops':'QUEUE','task_dead_letters':'ARCHIVE','chunks':'CHUNK','schema_migrations':'SCHEMA'}
INDEX_TYPES=('Index Scan','Index Only Scan','Bitmap Index Scan')
NODE_TYPES=('Aggregate','Result','Seq Scan','Index Scan','Index Only Scan','Bitmap Index Scan','Bitmap Heap Scan','BitmapAnd','BitmapOr','Limit','Sort','Incremental Sort','Group','Unique','Append','Merge Append','Nested Loop','Hash Join','Merge Join','Hash','Materialize','Memoize','CTE Scan','Subquery Scan','Gather','Gather Merge','WindowAgg','ProjectSet','SetOp','Function Scan','Values Scan')
ALLOWED_SQLSTATES=('42501','25006','57014','55P03','42P01','42703','42601','08006','08003','28P01','28000','53200','53300','53400','XX000')
# PG17 suppresses these per-node zero-valued counters. Their omission is retained.
OPTIONAL_ZERO=('Rows Removed by Filter','Rows Removed by Index Recheck')
ROOT_COUNTERS=('Shared Read Blocks','Shared Hit Blocks','Temp Read Blocks','Temp Written Blocks')
class PlanFailure(RuntimeError):
 def __init__(self,reason):self.reason=reason;super().__init__(reason)
def reject(reason):raise PlanFailure(reason)
def number(v,integer=False):
 try:valid=type(v) in (int,float) and math.isfinite(v) and v>=0 and (not integer or type(v) is int)
 except (OverflowError,TypeError):valid=False
 if not valid:reject('METRIC_INVALID')
 return v
def decode(raw):
 def pairs(items):
  value={}
  for k,v in items:
   if k in value:reject('JSON_DUPLICATE_KEY')
   value[k]=v
  return value
 try:return json.loads(raw.decode('utf-8','strict'),parse_constant=lambda _:reject('JSON_NONFINITE'),object_pairs_hook=pairs)
 except PlanFailure:raise
 except (ValueError,UnicodeError):reject('JSON_DECODE')
def properties_sql():
 return "SELECT json_build_object('role',current_user='synthetic_reader','ro',current_setting('transaction_read_only')='on','rr',current_setting('transaction_isolation')='repeatable read','statement',current_setting('statement_timeout')::interval=interval '8 seconds','lock',current_setting('lock_timeout')::interval=interval '2 seconds','backend',pg_backend_pid());"
def script(sql):
 return ('BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY; SET LOCAL statement_timeout=8000; SET LOCAL lock_timeout=2000;\n'
  '\\echo SYNTHETIC_PROPS_BEFORE\n'+properties_sql()+'\n\\echo SYNTHETIC_PLAN\nEXPLAIN (ANALYZE,BUFFERS,FORMAT JSON) '+sql+
  '\n\\echo SYNTHETIC_PROPS_AFTER\n'+properties_sql()+'\nCOMMIT;\n\\echo SYNTHETIC_COMPLETE\n').encode('utf-8','strict')
def frame(raw,record):
 try:lines=raw.decode('utf-8','strict').splitlines()
 except UnicodeError:reject('JSON_DECODE')
 marks=['SYNTHETIC_PROPS_BEFORE','SYNTHETIC_PLAN','SYNTHETIC_PROPS_AFTER','SYNTHETIC_COMPLETE'];ix=[]
 for mark in marks:
  found=[i for i,x in enumerate(lines) if x==mark]
  if len(found)!=1:reject('RESPONSE_FRAME')
  ix.append(found[0])
 if ix!=sorted(ix) or any(x.strip() for x in lines[:ix[0]]+lines[ix[-1]+1:]):reject('RESPONSE_FRAME')
 a=decode('\n'.join(lines[ix[0]+1:ix[1]]).encode());b=decode('\n'.join(lines[ix[2]+1:ix[3]]).encode())
 keys=('role','ro','rr','statement','lock')
 if type(a) is not dict or type(b) is not dict:reject('ROLE_SETTINGS_SHAPE')
 props={k:type(a.get(k)) is bool and a[k] and type(b.get(k)) is bool and b[k] for k in keys}
 props['same_backend']=type(a.get('backend')) is int and a['backend']>0 and a.get('backend')==b.get('backend') and type(b.get('backend')) is int
 record['role_settings']=props
 if not all(props.values()):reject('ROLE_SETTINGS')
 return '\n'.join(lines[ix[1]+1:ix[2]]).encode()
def measure(raw,record):
 document=decode(raw)
 if type(document) is not list or len(document)!=1 or type(document[0]) is not dict:reject('PLAN_SHAPE')
 item=document[0];root=item.get('Plan')
 if type(root) is not dict or 'Execution Time' not in item:reject('PLAN_SHAPE')
 metrics={'execution_ms':number(item['Execution Time']),'node_row_visits':0,'declared_index_nodes':0,'executed_index_nodes':0,'unexecuted_index_nodes':0,'executed_seq_scan_nodes':0,'executed_bitmap_heap_nodes':0,'rows_removed_by_index_recheck':0,'root_buffers':{},'nodes':[],'omitted_zero_counters':[],'chunk_executed_index_nodes':0,'executed_sort_nodes':0}
 record['metrics']=metrics
 for k in ROOT_COUNTERS:
  if k not in root:reject('METRIC_MISSING')
  metrics['root_buffers'][k]=number(root[k],True)
 def walk(node,inherited_relation=None):
  if type(node) is not dict or node.get('Node Type') not in NODE_TYPES:reject('NODE_SHAPE_OR_TYPE')
  for k in ('Actual Rows','Actual Loops'):
   if k not in node:reject('METRIC_MISSING')
  loops=number(node['Actual Loops'],True);rows=number(node['Actual Rows'],True);counters={}
  for k in OPTIONAL_ZERO:
   if k not in node:metrics['omitted_zero_counters'].append({'node_ordinal':len(metrics['nodes'])+1,'counter':k})
   counters[k]=number(node.get(k,0),True)
  relation=RELATIONS.get(node.get('Relation Name'),'NO_RELATION' if 'Relation Name' not in node else 'OTHER_RELATION')
  if relation=='OTHER_RELATION':reject('RELATION_CLASS_UNKNOWN')
  estimates={}
  for key in ('Plan Rows','Startup Cost','Total Cost'):
   if key not in node:reject('PLAN_ESTIMATE_MISSING')
   estimates[key]=number(node[key],key=='Plan Rows')
  if node['Node Type']=='Bitmap Index Scan' and relation=='NO_RELATION' and inherited_relation=='CHUNK':relation='CHUNK'
  entry={'estimates':estimates,'type':node['Node Type'],'relation_class':relation,'loops':loops,'rows':rows,'filtered':counters['Rows Removed by Filter'],'index_recheck':counters['Rows Removed by Index Recheck']};metrics['nodes'].append(entry)
  metrics['node_row_visits']=number(metrics['node_row_visits']+(rows+sum(counters.values()))*loops)
  metrics['rows_removed_by_index_recheck']=number(metrics['rows_removed_by_index_recheck']+counters['Rows Removed by Index Recheck']*loops)
  if node['Node Type'] in INDEX_TYPES:
   metrics['declared_index_nodes']+=1;metrics['executed_index_nodes']+=int(loops>0);metrics['unexecuted_index_nodes']+=int(loops==0);metrics['chunk_executed_index_nodes']+=int(loops>0 and relation=='CHUNK')
  metrics['executed_seq_scan_nodes']+=int(node['Node Type']=='Seq Scan' and loops>0)
  metrics['executed_bitmap_heap_nodes']+=int(node['Node Type']=='Bitmap Heap Scan' and loops>0)
  if node['Node Type'] in ('Sort','Incremental Sort') and loops>0:
   metrics['executed_sort_nodes']+=1
   method=node.get('Sort Method','INCREMENTAL_DETAILS_NOT_RELEASED' if node['Node Type']=='Incremental Sort' else 'UNKNOWN')
   if method not in ('quicksort','top-N heapsort','external merge','external sort','heapsort','INCREMENTAL_DETAILS_NOT_RELEASED'):reject('SORT_METHOD_UNKNOWN')
   entry['sort_method']=method
   if 'Sort Space Used' in node:entry['sort_space_kb']=number(node['Sort Space Used'])
  children=node.get('Plans',[])
  if type(children) is not list:reject('NODE_SHAPE_OR_TYPE')
  for child in children:walk(child,relation if node['Node Type']=='Bitmap Heap Scan' else inherited_relation)
 walk(root)
 b=metrics['root_buffers'];checks={'EXECUTION_MS':metrics['execution_ms']<2000,'ROW_VISITS':metrics['node_row_visits']<250000,'EXECUTED_INDEX_PATH':metrics['executed_index_nodes']>0,'SHARED_READ':b['Shared Read Blocks']<50000,'SHARED_HIT':b['Shared Hit Blocks']<100000,'TEMP_READ':b['Temp Read Blocks']==0,'TEMP_WRITTEN':b['Temp Written Blocks']==0}
 record['budget_checks']=checks
 for key,value in checks.items():
  if not value:reject('BUDGET_'+key)
 if record.get('query_class')=='index_probe':
  record['chunk_index_check']=metrics['chunk_executed_index_nodes']>0
  if not record['chunk_index_check']:reject('CHUNK_EXECUTED_INDEX_PATH')
 return metrics
def run_plans(result,plans,execute,global_deadline,clock=time.monotonic):
 result['cost_observations']=[];result['cost_batch']={'status':'RUNNING','completed':0};start=clock()
 try:
  if type(plans) is not list or len(plans)!=4:reject('PLAN_CONTRACT')
  for position,p in enumerate(plans,1):
   if p.get('position')!=position or [x.get('name') for x in p.get('queries',[])]!=list(QUERY_CLASSES):reject('PLAN_CONTRACT')
   for q in p['queries']:
    record={'ordinal':len(result['cost_observations'])+1,'position':position,'query_class':q['name'],'stage':'BEFORE_EXEC','status':'RUNNING','command_exit_code':'NOT_OBSERVED','sqlstate':'UNKNOWN','stdout_bytes':None,'stderr_bytes':None};result['cost_observations'].append(record)
    now=clock();remaining_global=global_deadline-now;remaining_batch=60-(now-start)
    if remaining_global<=0:reject('GLOBAL_DEADLINE')
    if remaining_batch<=0:reject('BATCH_DEADLINE')
    timeout=min(20,remaining_global,remaining_batch);record['timeout_seconds']=timeout;record['timeout_limiter']='GLOBAL' if timeout==remaining_global else 'BATCH' if timeout==remaining_batch else 'SUBPROCESS';callstart=clock()
    try:r=execute(script(q['sql']),timeout)
    except subprocess.TimeoutExpired as e:
     record.update({'stage':'SUBPROCESS_TIMEOUT','stdout_bytes':len(e.output) if type(e.output) is bytes else None,'stderr_bytes':len(e.stderr) if type(e.stderr) is bytes else None,'client_wall_seconds':number(clock()-callstart)});reject('SUBPROCESS_TIMEOUT')
    except Exception:reject('CLIENT_START_FAILURE')
    if type(r.returncode) is not int or type(r.stdout) is not bytes or type(r.stderr) is not bytes:reject('CLIENT_RESPONSE_SHAPE')
    record['command_exit_code']=r.returncode if -255<=r.returncode<=255 else 'OTHER';record['stdout_bytes']=len(r.stdout);record['stderr_bytes']=len(r.stderr);record['client_wall_seconds']=number(clock()-callstart);record['stage']='AFTER_EXEC'
    codes=re.findall(rb'(?<![A-Z0-9])([A-Z0-9]{5})(?![A-Z0-9])',r.stderr);record['sqlstate']=next((x.decode() for x in codes if x.decode() in ALLOWED_SQLSTATES),'UNKNOWN')
    if r.returncode!=0:reject('CLIENT_NONZERO')
    if r.stderr:reject('NONEMPTY_STDERR')
    if clock()>=global_deadline:reject('GLOBAL_DEADLINE')
    if clock()-start>=60:reject('BATCH_DEADLINE')
    record['stage']='ROLE_SETTINGS';raw=frame(r.stdout,record);record['stage']='PLAN_PARSE_AND_METRICS';measure(raw,record);record['stage']='AFTER_ASSERT';record['status']='PASS';result['cost_batch']['completed']+=1
  elapsed=clock()-start;total=sum(x['metrics']['execution_ms'] for x in result['cost_observations']);checks={'COUNT20':result['cost_batch']['completed']==20,'TOTAL_SQL_MS':total<30000,'TOTAL_WALL':elapsed<60};result['cost_batch'].update({'checks':checks,'sql_ms':total,'wall_seconds':elapsed})
  for k,v in checks.items():
   if not v:reject('BATCH_'+k)
  result['cost_batch']['status']='PASS'
 except PlanFailure as e:
  if result['cost_observations'] and result['cost_observations'][-1]['status']=='RUNNING':result['cost_observations'][-1].update({'status':'FAIL','reason':e.reason})
  result['cost_batch'].update({'status':'FAIL','reason':e.reason,'wall_seconds':max(0,clock()-start)});raise
 except Exception:
  if result['cost_observations'] and result['cost_observations'][-1]['status']=='RUNNING':result['cost_observations'][-1].update({'status':'FAIL','reason':'FRAMEWORK_CONTRACT'})
  result['cost_batch'].update({'status':'FAIL','reason':'FRAMEWORK_CONTRACT','wall_seconds':max(0,clock()-start)});raise PlanFailure('FRAMEWORK_CONTRACT') from None
