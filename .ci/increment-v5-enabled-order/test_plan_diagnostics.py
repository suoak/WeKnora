import copy,json,math,subprocess,unittest
from types import SimpleNamespace
import plan_diagnostics as d
def item():return {'Plan':{'Node Type':'Index Scan','Relation Name':'chunks','Actual Rows':1,'Actual Loops':1,'Plan Rows':1,'Startup Cost':0.0,'Total Cost':1.0,'Shared Read Blocks':0,'Shared Hit Blocks':1,'Temp Read Blocks':0,'Temp Written Blocks':0},'Execution Time':1}
def output(plan=None,props=None):
 p=props or {'role':True,'ro':True,'rr':True,'statement':True,'lock':True,'backend':1}
 return ('SYNTHETIC_PROPS_BEFORE\n'+json.dumps(p)+'\nSYNTHETIC_PLAN\n'+json.dumps([plan or item()])+'\nSYNTHETIC_PROPS_AFTER\n'+json.dumps(p)+'\nSYNTHETIC_COMPLETE\n').encode()
def catalog():return [{'position':i,'queries':[{'name':n,'sql':'SELECT 1;'} for n in d.QUERY_CLASSES]} for i in range(1,5)]
class Tests(unittest.TestCase):
 def batch(self,change=None,fail_at=2,deadline=1000,clock=lambda:0):
  calls=[];o={}
  def execute(sql,timeout):
   calls.append((sql,timeout));r=SimpleNamespace(returncode=0,stdout=output(),stderr=b'')
   return change(r) if change and len(calls)==fail_at else r
  try:d.run_plans(o,catalog(),execute,deadline,clock)
  except d.PlanFailure:pass
  return o,calls
 def fail(self,change,reason):
  o,calls=self.batch(change);self.assertEqual(len(calls),2);self.assertEqual(o['cost_batch']['completed'],1);self.assertEqual(o['cost_observations'][0]['status'],'PASS');self.assertEqual(o['cost_observations'][1]['reason'],reason)
 def test_complete20(self):
  o,c=self.batch();self.assertEqual(o['cost_batch']['status'],'PASS');self.assertEqual(len(c),20);self.assertTrue(all(x['role_settings']['same_backend'] for x in o['cost_observations']))
 def test_client_nonzero_preserves_first(self):self.fail(lambda r:SimpleNamespace(returncode=2,stdout=b'',stderr=b'ERROR: 42501 synthetic'), 'CLIENT_NONZERO')
 def test_sqlstate_and_no_raw(self):
  o,_=self.batch(lambda r:SimpleNamespace(returncode=2,stdout=b'SYNTHETIC_SECRET',stderr=b'ERROR 42501 SYNTHETIC_SECRET'));s=json.dumps(o);self.assertNotIn('SYNTHETIC_SECRET',s);self.assertEqual(o['cost_observations'][1]['sqlstate'],'42501')
 def test_warning_not_ignored(self):self.fail(lambda r:SimpleNamespace(returncode=0,stdout=r.stdout,stderr=b'SYNTHETIC_WARNING'),'NONEMPTY_STDERR')
 def test_subprocess_timeout(self):
  def timeout(r):raise subprocess.TimeoutExpired('synthetic',1)
  self.fail(timeout,'SUBPROCESS_TIMEOUT')
 def test_start_error(self):
  def start(r):raise OSError('SYNTHETIC_SECRET')
  self.fail(start,'CLIENT_START_FAILURE')
 def test_dirty_stdout(self):self.fail(lambda r:SimpleNamespace(returncode=0,stdout=b'COMMAND TAG\n'+r.stdout,stderr=b''),'RESPONSE_FRAME')
 def test_invalid_utf8(self):self.fail(lambda r:SimpleNamespace(returncode=0,stdout=b'\xff',stderr=b''),'JSON_DECODE')
 def test_second_json_document(self):self.assert_bad_measure(json.dumps([item()]).encode()+b'[]','JSON_DECODE')
 def test_duplicate_metric_key(self):self.assert_bad_measure(json.dumps([item()]).replace('"Execution Time": 1','"Execution Time": 2000, "Execution Time": 1').encode(),'JSON_DUPLICATE_KEY')
 def test_second_array_element(self):self.assert_bad_measure(json.dumps([item(),item()]).encode(),'PLAN_SHAPE')
 def test_missing_plan(self):self.assert_bad_measure(b'[{}]','PLAN_SHAPE')
 def test_unexecuted_index(self):
  p=item();p['Plan']['Actual Loops']=0;self.assert_bad_measure(json.dumps([p]).encode(),'BUDGET_EXECUTED_INDEX_PATH')
 def test_unexecuted_index_plus_executed_seq(self):
  p=item();p['Plan']['Node Type']='Seq Scan';child=copy.deepcopy(p['Plan']);child['Node Type']='Index Scan';child['Actual Loops']=0;p['Plan']['Plans']=[child];self.assert_bad_measure(json.dumps([p]).encode(),'BUDGET_EXECUTED_INDEX_PATH')
 def test_missing_required_counter(self):
  for k in d.ROOT_COUNTERS:
   with self.subTest(k=k):p=item();del p['Plan'][k];self.assert_bad_measure(json.dumps([p]).encode(),'METRIC_MISSING')
 def test_missing_execution(self):
  p=item();del p['Execution Time'];self.assert_bad_measure(json.dumps([p]).encode(),'PLAN_SHAPE')
 def test_invalid_metrics(self):
  for v in (-1,True,'0',None,float('nan'),float('inf')):
   with self.subTest(v=v):p=item();p['Execution Time']=v;self.assert_bad_measure(json.dumps([p]).encode(),'JSON_NONFINITE' if type(v) is float and not math.isfinite(v) else 'METRIC_INVALID')
 def test_missing_node_actual(self):
  for k in ('Actual Rows','Actual Loops'):
   p=item();del p['Plan'][k];self.assert_bad_measure(json.dumps([p]).encode(),'METRIC_MISSING')
 def test_invalid_fractional_node_counters(self):
  for k in ('Actual Rows','Actual Loops','Rows Removed by Filter','Rows Removed by Index Recheck'):
   p=item();p['Plan'][k]=0.5;self.assert_bad_measure(json.dumps([p]).encode(),'METRIC_INVALID')
 def test_optional_zero_is_visible(self):
  r={};d.measure(json.dumps([item()]).encode(),r);self.assertEqual(len(r['metrics']['omitted_zero_counters']),2)
 def test_metrics_before_assert(self):
  p=item();p['Execution Time']=2000;r={}
  with self.assertRaises(d.PlanFailure):d.measure(json.dumps([p]).encode(),r)
  self.assertEqual(r['metrics']['execution_ms'],2000);self.assertFalse(r['budget_checks']['EXECUTION_MS'])
 def test_later_parse_and_metric_failure_preserve_first(self):
  for key,value,reason in [('Execution Time',2000,'BUDGET_EXECUTION_MS'),('Actual Rows',250000,'BUDGET_ROW_VISITS'),('Temp Read Blocks',1,'BUDGET_TEMP_READ'),('Actual Loops',0,'BUDGET_EXECUTED_INDEX_PATH')]:
   p=item();(p if key=='Execution Time' else p['Plan'])[key]=value
   self.fail(lambda r:SimpleNamespace(returncode=0,stdout=output(p),stderr=b''),reason)
  self.fail(lambda r:SimpleNamespace(returncode=0,stdout=r.stdout.replace(b'"Plan":',b'"Plan"'),stderr=b''),'JSON_DECODE')
 def test_invalid_command_response(self):self.fail(lambda r:SimpleNamespace(returncode=False,stdout=r.stdout,stderr=b''),'CLIENT_RESPONSE_SHAPE')
 def test_all_boundaries(self):
  changes=[('Execution Time',2000,'BUDGET_EXECUTION_MS'),('Actual Rows',250000,'BUDGET_ROW_VISITS'),('Shared Read Blocks',50000,'BUDGET_SHARED_READ'),('Shared Hit Blocks',100000,'BUDGET_SHARED_HIT'),('Temp Read Blocks',1,'BUDGET_TEMP_READ'),('Temp Written Blocks',1,'BUDGET_TEMP_WRITTEN')]
  for k,v,reason in changes:
   with self.subTest(k=k):p=item();(p if k=='Execution Time' else p['Plan'])[k]=v;self.assert_bad_measure(json.dumps([p]).encode(),reason)
 def test_unknown_relation_closed(self):
  p=item();p['Plan']['Relation Name']='SYNTHETIC_SECRET';self.assert_bad_measure(json.dumps([p]).encode(),'RELATION_CLASS_UNKNOWN')
 def test_invalid_node_closed(self):
  p=item();p['Plan']['Node Type']='SYNTHETIC_SECRET';self.assert_bad_measure(json.dumps([p]).encode(),'NODE_SHAPE_OR_TYPE')
 def test_role_settings_fail(self):
  props={'role':False,'ro':True,'rr':True,'statement':True,'lock':True,'backend':1};self.fail(lambda r:SimpleNamespace(returncode=0,stdout=output(props=props),stderr=b''),'ROLE_SETTINGS')
 def test_backend_mismatch(self):
  raw=output().replace(b'"backend": 1',b'"backend": 2',1);self.fail(lambda r:SimpleNamespace(returncode=0,stdout=raw,stderr=b''),'ROLE_SETTINGS')
 def test_global_deadline(self):
  o,c=self.batch(deadline=0);self.assertEqual(o['cost_batch']['reason'],'GLOBAL_DEADLINE');self.assertEqual(len(c),0)
 def test_batch_deadline(self):
  n=[-1]
  def clock():n[0]+=1;return 0 if n[0]==0 else 60
  o,c=self.batch(clock=clock);self.assertEqual(o['cost_batch']['reason'],'BATCH_DEADLINE');self.assertEqual(len(c),0)
 def test_global_remaining_limits_call(self):
  o,c=self.batch(deadline=3);self.assertTrue(all(x[1]==3 for x in c))
 def test_total_sql_boundary(self):
  p=item();p['Execution Time']=1500
  o,c=self.batch(lambda r:SimpleNamespace(returncode=0,stdout=output(p),stderr=b''),fail_at=-1)
  # Every response must be 1500 ms to hit exact batch threshold.
  o={};execute=lambda *a:SimpleNamespace(returncode=0,stdout=output(p),stderr=b'')
  with self.assertRaises(d.PlanFailure):d.run_plans(o,catalog(),execute,1000,lambda:0)
  self.assertEqual(o['cost_batch']['completed'],20);self.assertEqual(o['cost_batch']['reason'],'BATCH_TOTAL_SQL_MS');self.assertEqual(len(o['cost_observations']),20)
 def test_contract_order(self):
  p=catalog();p[0]['queries'].reverse();o={}
  with self.assertRaises(d.PlanFailure):d.run_plans(o,p,lambda *a:None,1000,lambda:0)
  self.assertEqual(o['cost_batch']['reason'],'PLAN_CONTRACT')
 def assert_bad_measure(self,raw,reason):
  with self.assertRaises(d.PlanFailure) as e:d.measure(raw,{})
  self.assertEqual(e.exception.reason,reason)
if __name__=='__main__':unittest.main()
