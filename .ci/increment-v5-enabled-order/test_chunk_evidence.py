import json,copy,unittest
from test_plan_diagnostics import item
from plan_diagnostics import measure,PlanFailure
class ChunkEvidence(unittest.TestCase):
 def test_direct_chunk_index(self):
  r={'query_class':'index_probe'};measure(json.dumps([item()]).encode(),r);self.assertTrue(r['chunk_index_check'])
 def test_unrelated_index_does_not_satisfy_chunk(self):
  p=item();p['Plan']['Relation Name']='knowledges';r={'query_class':'index_probe'}
  with self.assertRaises(PlanFailure) as e:measure(json.dumps([p]).encode(),r)
  self.assertEqual(e.exception.reason,'CHUNK_EXECUTED_INDEX_PATH');self.assertFalse(r['chunk_index_check'])
 def test_bitmap_index_inherits_chunk_heap_relation(self):
  p=item();root=p['Plan'];root['Node Type']='Bitmap Heap Scan';child=copy.deepcopy(root);child['Node Type']='Bitmap Index Scan';del child['Relation Name'];root['Plans']=[child];r={'query_class':'index_probe'};measure(json.dumps([p]).encode(),r);self.assertTrue(r['chunk_index_check'])
 def test_missing_estimate_rejects(self):
  for k in ('Plan Rows','Startup Cost','Total Cost'):
   p=item();del p['Plan'][k]
   with self.assertRaises(PlanFailure) as e:measure(json.dumps([p]).encode(),{})
   self.assertEqual(e.exception.reason,'PLAN_ESTIMATE_MISSING')
 def test_sort_estimate_and_method_visible(self):
  p=item();root=p['Plan'];child=copy.deepcopy(root);root['Node Type']='Sort';del root['Relation Name'];root['Plans']=[child];root['Sort Method']='top-N heapsort';root['Sort Space Used']=25;r={'query_class':'index_probe'};measure(json.dumps([p]).encode(),r);self.assertEqual(r['metrics']['executed_sort_nodes'],1);self.assertEqual(r['metrics']['nodes'][0]['sort_method'],'top-N heapsort')
 def test_unexecuted_chunk_index_rejected(self):
  p=item();p['Plan']['Actual Loops']=0
  with self.assertRaises(PlanFailure):measure(json.dumps([p]).encode(),{'query_class':'index_probe'})
if __name__=='__main__':unittest.main()
