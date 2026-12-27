import json,time,unittest
from types import SimpleNamespace
from fixture_observations import observe
from plan_diagnostics import PlanFailure
def value():return {'groups':[{'position':i,'total_rows':10002,'knowledge_rows':1002 if i==1 else 0,'eligible_rows':1000 if i==1 else 0,'enabled_rows':1000 if i==1 else 0} for i in range(1,5)],'planner':{'seqscan':True,'indexscan':True,'indexonlyscan':True,'bitmapscan':True,'random_page_cost':4.0,'seq_page_cost':1.0,'cpu_tuple_cost':.01}}
class FixtureObservations(unittest.TestCase):
 def go(self,v):return observe(lambda *a:SimpleNamespace(returncode=0,stderr=b'',stdout=json.dumps(v).encode()),time.monotonic()+10)
 def test_counts_and_fraction(self):self.assertAlmostEqual(self.go(value())['groups'][0]['candidate_fraction'],1000/10002)
 def test_no_false_ordering_switch(self):
  v=value();v['planner']['seqscan']=False
  with self.assertRaises(PlanFailure):self.go(v)
 def test_invalid_counts(self):
  v=value();v['groups'][0]['enabled_rows']=2000
  with self.assertRaises(PlanFailure):self.go(v)
if __name__=='__main__':unittest.main()
