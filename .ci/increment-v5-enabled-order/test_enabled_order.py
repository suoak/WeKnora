"""Portable row semantics only. SQLite plans are never PG17 evidence."""
import random,sqlite3,unittest
from query_plan import make_plan
def selector(position=1):
 q=next(x['sql'] for x in make_plan(position,1,'synthetic-kb-'+str(position),'synthetic-doc-'+str(position),position,1,'')['queries'] if x['name']=='index_probe')
 return q.split('WITH x AS (',1)[1].split(') SELECT COUNT(*)',1)[0]
def sample(rows,position=1,ordered=True):
 c=sqlite3.connect(':memory:');c.execute('CREATE TABLE chunks(tenant_id INTEGER,knowledge_id TEXT,deleted_at TEXT,is_enabled BOOLEAN NOT NULL,status INTEGER NOT NULL)')
 c.executemany('INSERT INTO chunks VALUES(?,?,?,?,?)',rows)
 sql=selector(position)
 if not ordered:sql=sql.replace(' ORDER BY is_enabled DESC','')
 got=[x[0] for x in c.execute(sql)];c.close();return got
def classification(got):return 'NO_CHUNK_ROWS' if not got else 'PRESENT_MARKER' if 2 in got else 'NOT_PROVEN' if len(got)>128 else 'NO_MARKER_IN_COMPLETE_PROBE'
def row(enabled=True,status=0,tenant=1,deleted=None,position=1):return (tenant,'synthetic-doc-'+str(position),deleted,enabled,status)
class EnabledOrder(unittest.TestCase):
 def test_all_four_same_policy(self):
  for i in range(1,5):self.assertIn('ORDER BY is_enabled DESC LIMIT 129',selector(i))
 def test_no_enabled_filter_or_extra_tie_key(self):
  q=selector();self.assertNotIn('is_enabled=',q);self.assertEqual(q.split('ORDER BY ')[1],'is_enabled DESC LIMIT 129')
 def test_disabled_marker_hidden_in_incomplete_sample(self):
  rows=[row(False,2)]+[row() for _ in range(129)];got=sample(rows);self.assertEqual(len(got),129);self.assertNotIn(2,got);self.assertEqual(classification(got),'NOT_PROVEN')
 def test_complete_sample_includes_disabled_marker(self):
  got=sample([row(False,2)]+[row() for _ in range(127)]);self.assertEqual(classification(got),'PRESENT_MARKER')
 def test_complete_disabled_rows_not_removed(self):
  got=sample([row(False) for _ in range(128)]);self.assertEqual(len(got),128);self.assertEqual(classification(got),'NO_MARKER_IN_COMPLETE_PROBE')
 def test_original_counterexample_changes_marker_visibility(self):
  rows=[row(False,2)]+[row() for _ in range(129)];self.assertEqual(classification(sample(rows,ordered=False)),'PRESENT_MARKER');self.assertEqual(classification(sample(rows)),'NOT_PROVEN')
 def test_ties_do_not_imply_whole_population_absence(self):
  for seed in range(20):
   rows=[row() for _ in range(129)]+[row(True,2)];random.Random(seed).shuffle(rows);self.assertIn(classification(sample(rows)),('PRESENT_MARKER','NOT_PROVEN'))
 def test_ties_complete_marker_always_present(self):
  rows=[row() for _ in range(127)]+[row(True,2)];random.Random(7).shuffle(rows);self.assertEqual(classification(sample(rows)),'PRESENT_MARKER')
 def test_128_129_130_sentinel(self):
  for n in (128,129,130):self.assertEqual(classification(sample([row()]*n)),'NO_MARKER_IN_COMPLETE_PROBE' if n==128 else 'NOT_PROVEN')
 def test_soft_delete_and_tenant_excluded_before_limit(self):
  rows=[row(True,2,tenant=2)]*130+[row(True,2,deleted='synthetic-deleted')]*130+[row(False)]
  self.assertEqual(sample(rows),[0]);self.assertEqual(classification(sample(rows)),'NO_MARKER_IN_COMPLETE_PROBE')
 def test_other_positions_empty(self):
  for i in (2,3,4):self.assertEqual(classification(sample([row()]*130,i)),'NO_CHUNK_ROWS')
 def test_enabled_first_does_not_search_status(self):
  rows=[row(False,2)]*129+[row(True)]*129;self.assertEqual(set(sample(rows)),{0});self.assertEqual(classification(sample(rows)),'NOT_PROVEN')
if __name__=='__main__':unittest.main()
