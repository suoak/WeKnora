from pathlib import Path
import importlib.util,json,unittest
HERE=Path(__file__).resolve().parent
spec=importlib.util.spec_from_file_location('v',HERE/'verify_events.py');v=importlib.util.module_from_spec(spec);spec.loader.exec_module(v)
class TestStrictVerifier(unittest.TestCase):
 def setUp(self):
  self.manifest=json.loads((HERE/'expected.json').read_text());self.rows=[]
  for root,children in self.manifest['roots'].items():
   for name in [root]+[root+'/'+child for child in children]:self.rows.extend([{'Test':name,'Action':'run'},{'Test':name,'Action':'pass'}])
  self.rows.append({'Action':'pass','Package':self.manifest['expected_package']})
  for row in self.rows:row['Package']=self.manifest['expected_package']
 def check(self,rows):return v.verify('\n'.join(map(json.dumps,rows)),self.manifest)
 def test_exact(self):self.assertEqual(19,self.check(self.rows)['subcases'])
 def test_missing(self):
  with self.assertRaises(ValueError):self.check(self.rows[2:])
 def test_extra(self):
  with self.assertRaises(ValueError):self.check(self.rows+[{'Test':'unexpected','Action':'run','Package':self.manifest['expected_package']}])
 def test_skip(self):
  with self.assertRaises(ValueError):self.check(self.rows+[{'Action':'skip'}])
 def test_fail(self):
  with self.assertRaises(ValueError):self.check(self.rows+[{'Action':'fail'}])
 def test_duplicate(self):
  with self.assertRaises(ValueError):self.check(self.rows+self.rows[:2])
 def test_wrong_package(self):
  rows=[dict(row) for row in self.rows];rows[0]['Package']='foreign'
  with self.assertRaises(ValueError):self.check(rows)
 def test_missing_package(self):
  rows=[dict(row) for row in self.rows];rows[0].pop('Package')
  with self.assertRaises(ValueError):self.check(rows)
 def test_build_fail(self):
  with self.assertRaises(ValueError):self.check(self.rows+[{'Action':'build-fail','ImportPath':'dependency'}])
if __name__=='__main__':unittest.main(verbosity=2)
