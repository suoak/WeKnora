import ast,hashlib,importlib.util,json,unittest
from pathlib import Path
from unittest.mock import patch
p=Path(__file__).with_name('inventory.py');s=importlib.util.spec_from_file_location('public_inventory',p);m=importlib.util.module_from_spec(s);s.loader.exec_module(m)
class Inventory(unittest.TestCase):
 def test_only_package_query_can_start_process(self):
  tree=ast.parse(p.read_bytes());calls=[n for n in ast.walk(tree) if isinstance(n,ast.Call) and isinstance(n.func,ast.Attribute) and getattr(n.func.value,'id',None)=='subprocess'];self.assertEqual(len(calls),2);self.assertTrue(all(n.func.attr=='run' for n in calls));text=p.read_text();self.assertNotIn('socket',text);self.assertNotIn('getuid',text);self.assertNotIn('gethostname',text)
 def test_fingerprint_ignores_ephemeral_context(self):
  a={'tools':{},'modules':{},'python':'synthetic','zlib':{},'context':{'run':'old'}};b={**a,'context':{'run':'new'}};self.assertEqual(m.fingerprint(a),m.fingerprint(b))
 def test_fingerprint_detects_new_dependency(self):
  a={'tools':{'x':{'sha256':'a'}},'modules':{},'python':'synthetic','zlib':{}};b={**a,'tools':{'x':{'sha256':'b'}}};self.assertNotEqual(m.fingerprint(a),m.fingerprint(b))
 def test_allowlisted_env_contains_no_identity_or_auth(self):
  self.assertEqual(set(m.ENV_KEYS),{'WITNESS_REPOSITORY_ID','WITNESS_RUN_ID','WITNESS_ATTEMPT','WITNESS_SOURCE_SHA','WITNESS_IMAGE_OS','WITNESS_IMAGE_VERSION'})
 def test_no_module_import(self):
  tree=ast.parse(p.read_bytes());names=[a.name for n in ast.walk(tree) if isinstance(n,ast.Import) for a in n.names];self.assertNotIn('paramiko',names);self.assertNotIn('cryptography',names)
 def test_unsupported_local_platform_stops(self):
  with patch.object(m.sys,'platform','synthetic-unsupported'):self.assertEqual(m.collect()['missing'],['DEDICATED_LINUX'])
if __name__=='__main__':unittest.main()
