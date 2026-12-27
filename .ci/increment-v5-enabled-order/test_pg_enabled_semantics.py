import json,time,unittest
from types import SimpleNamespace
from pg_enabled_semantics import validate
from test_plan_diagnostics import catalog
from query_plan import make_plan
from plan_diagnostics import PlanFailure
def response():
 values=[('SYNTHETIC_BIASED',129,True,'NOT_PROVEN'),('SYNTHETIC_COMPLETE',128,False,'PRESENT_MARKER'),('SYNTHETIC_EXCLUDED',0,False,'NO_CHUNK_ROWS')]
 return ''.join(m+'\n'+json.dumps([{'sampled_chunk_rows':n,'probe_incomplete':b,'indexed_marker_class':c}])+'\n' for m,n,b,c in values).encode()
class PgEnabledSemantics(unittest.TestCase):
 def invoke(self,raw=None,stderr=b''):
  plans=[make_plan(i,1,'synthetic-kb-'+str(i),'synthetic-doc-'+str(i),i,1,'') for i in range(1,5)]
  def execute(sql,timeout):
   self.assertNotIn(b'FROM chunks ',sql);self.assertNotIn(b'INSERT INTO chunks ',sql);self.assertIn(b'CREATE TEMP TABLE',sql);self.assertTrue(sql.endswith(b'ROLLBACK;\n'));self.assertEqual(sql.count(b'ORDER BY is_enabled DESC LIMIT 129'),3)
   return SimpleNamespace(returncode=0,stdout=response() if raw is None else raw,stderr=stderr)
  return validate(execute,plans,time.monotonic()+10)
 def test_exact_three_cases_and_no_fixture_mutation(self):self.assertEqual(self.invoke()['fixture_mutations'],0)
 def test_dirty_prefix_rejected(self):
  with self.assertRaises(PlanFailure):self.invoke(b'UNEXPECTED\n'+response())
 def test_warning_rejected(self):
  with self.assertRaises(PlanFailure):self.invoke(stderr=b'SYNTHETIC_WARNING')
 def test_no_marker_cannot_mean_absence(self):
  with self.assertRaises(PlanFailure):self.invoke(response().replace(b'NOT_PROVEN',b'NO_MARKER_IN_COMPLETE_PROBE'))
 def test_duplicate_frame_rejected(self):
  with self.assertRaises(PlanFailure):self.invoke(response()+b'SYNTHETIC_COMPLETE\n')
if __name__=='__main__':unittest.main()
