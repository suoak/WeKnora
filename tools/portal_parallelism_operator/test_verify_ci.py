"""The artifact gate must reject missing tests and an accidentally enabled helper."""
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

SCRIPT=Path(__file__).with_name('verify_ci.py')
SOURCE=SCRIPT.read_text()
import ast
TREE=ast.parse(SOURCE)
REQUIRED={node.targets[0].id:ast.literal_eval(node.value) for node in TREE.body
          if isinstance(node,ast.Assign) and isinstance(node.targets[0],ast.Name)
          and node.targets[0].id in {'service','router'}}

class GateTest(unittest.TestCase):
 def test_missing_failure_skip_and_default_inclusion_are_rejected(self):
  for variant in ['valid','missing','failed','unexpected_skip','default_helper']:
   with self.subTest(variant=variant), tempfile.TemporaryDirectory() as directory:
    folder=Path(directory)
    operator='TestControlledPortalBatchParallelismOperator'
    for filename,required,skipped in [('service-tests.jsonl',REQUIRED['service'],[]),
     ('router-tests.jsonl',REQUIRED['router'],[operator]),('default-tests.jsonl',set(),[operator])]:
     events=[{'Action':'pass','Test':test} for test in sorted(required)]
     if filename=='service-tests.jsonl':
      if variant=='missing': events=events[1:]
      if variant=='failed': events.append({'Action':'fail','Test':'synthetic/subcase'})
      if variant=='unexpected_skip': events.append({'Action':'skip','Test':'synthetic/subcase'})
     events += [{'Action':'skip','Test':test} for test in skipped]+[{'Action':'pass'}]
     (folder/filename).write_text('\n'.join(json.dumps(e) for e in events)+'\n')
    packages=[{'GoFiles':[],'TestGoFiles':[]},{'GoFiles':[],'TestGoFiles':[]}]
    if variant=='default_helper': packages[0]['GoFiles']=['portal_parallelism_operator.go']
    (folder/'default-packages.json').write_text('\n'.join(json.dumps(p) for p in packages))
    result=subprocess.run([sys.executable,str(SCRIPT),str(folder)],capture_output=True)
    self.assertEqual(result.returncode==0,variant=='valid')

if __name__=='__main__': unittest.main()
