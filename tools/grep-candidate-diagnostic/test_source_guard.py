import importlib.util
from pathlib import Path
import unittest
spec=importlib.util.spec_from_file_location('guard',Path(__file__).with_name('source_guard.py'));guard=importlib.util.module_from_spec(spec);spec.loader.exec_module(guard)
class TestIdentity(unittest.TestCase):
 def test_exact(self):guard.validate_identity('a'*40,'a'*40,'a'*40,'workflow_dispatch')
 def test_mismatch(self):
  with self.assertRaises(ValueError):guard.validate_identity('a'*40,'b'*40,'a'*40,'workflow_dispatch')
 def test_wrong_event(self):
  with self.assertRaises(ValueError):guard.validate_identity('a'*40,'a'*40,'a'*40,'pull_request')
 def test_missing(self):
  with self.assertRaises(ValueError):guard.validate_identity('','a'*40,'a'*40,'workflow_dispatch')
if __name__=='__main__':unittest.main(verbosity=2)
